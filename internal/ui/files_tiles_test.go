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
// the lock screen; closing a tile forgets its views only; and the entry point
// adds a Files tile, shown at once on a narrow window.
func TestFilesTilesVM(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/app.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js: status = %d", rec.Code)
	}
	appJS := rec.Body.String()

	// "＋ Tile" (header, Pod row menu, tile switcher) is the entry point.
	if !strings.Contains(appJS, `else if (kind === "files") openFilesTileForPod(podId);`) {
		t.Error(`app.js: addToolTileForPod must open a Files tile for kind "files"`)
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
		slice("// Files state comes in two parts:", "function cancelWorkspaceAutoRefresh(ws)"),
		slice("function renderWorkspacePaneIfVisible(podId)", "function syncWorkspacePane()"),
		slice("function filterInternalEntries(entries)", "async function ensureWorkspaceDir("),
		slice("function isAnyFilesViewVisibleForPod(podId)", "function workspaceEntriesSignature(entries)"),
		slice("function placeToolTileBeside(", "// ---- Files tiles ----"),
		slice("// ---- Files tiles ----", "function renderMain("),
		slice("// A Pod locked: its Files cache drops", "function resetUnlockedWorkspaceState(podId)"),
		slice("async function ensureWorkspaceDir(", "async function toggleWorkspaceFolder("),
		"const normalizeWorkspaceDirPath = (p) => p;",
	}, "\n")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const pods = [{ id: "p1", slug: "web" }, { id: "p2", slug: "infra" }];
const locked = new Set();
const fetches = [];
const renders = [];
const calls = { toast: [], wsView: [], unlock: [], render: 0, layout: [], narrow: [] };
const gone = new Set();
const observers = [];
class FakeResizeObserver {
  constructor(cb) { this.cb = cb; this.disconnected = false; observers.push(this); }
  observe() {}
  disconnect() { this.disconnected = true; }
}
const listing = (dir) => [{ name: "a.md", path: dir + "/a.md", is_dir: false, size: 1 }, { name: "b.txt", path: dir + "/b.txt", is_dir: false, size: 1 }];
const sb = {
  state: { pods, workspaceByPod: new Map(), filesViews: new Map(), tileRoot: null, focusedTileId: "", focusedToolTileId: "" },
  activeWsContextMenu: null,
  WORKSPACE_AUTOREFRESH_DEBOUNCE_MS: 300,
  selectedPodId: "p1",
  collapsed: false,
  storageGet: () => null,
  clampWorkspaceGalleryZoom: (n) => n,
  loadPersistedOpenDirsForPod: () => [],
  persistOpenDirsForPod() {}, pruneOpenDir() {},
  selectedPod: () => pods.find((p) => p.id === sb.selectedPodId) || null,
  isPodLocked: (p) => Boolean(p && locked.has(p.id)),
  fetchWorkspaceDir: (podId, dir) => {
    fetches.push(podId + ":" + dir);
    if (gone.has(dir)) return Promise.reject(Object.assign(new Error("404 not found"), { status: 404 }));
    return Promise.resolve(listing(dir));
  },
  ResizeObserver: FakeResizeObserver,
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
  flushWorkspaceAutoRefresh() {},
  openWorkspaceTarget: (podId, path, opts) => { opts.view.filePath = path; },
  isDemoMode: () => false,
  syncFilesViewLayoutFor: (ws) => calls.layout.push(ws.viewId),
  requestAnimationFrame: (fn) => fn(),
  setTimeout: () => 0, clearTimeout() {},
  computeChatTilingCollapsed: () => sb.collapsed,
  applyTileLayoutMode: () => { const prev = { collapsed: sb.state.tileCollapsed }; sb.state.tileCollapsed = Boolean(sb.collapsed); sb.state.tileMode = sb.collapsed === "tucked" ? "tucked" : sb.state.tileCollapsed ? "narrow" : "wide"; return prev; },
  showNarrowTile: (id) => calls.narrow.push(id),
  noteTileCollapsedChange: () => {},
  noteTileLayoutChange: () => {},
  toast: (m) => calls.toast.push(m),
  openUnlockPodModal: (id) => calls.unlock.push(id),
  // Where a new tool tile goes (app.js reads the window there): beside the anchor, on its right.
  currentToolTilePlacement: (root, anchor) => ({ anchorId: anchor ? anchor.id : "", zone: "right" }),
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
  const side = view("T0", "p1");
  const v1 = view("T1", "p1");
  const cache = run("getWsPodCache")("p1");
  assert.equal(side, view("T0", "p1"), "getFilesView returns the same view for the same tile and Pod");
  assert.equal(v1.dirEntries, cache.dirEntries, "a view reads the Pod cache's listings");
  assert.equal(side.openDirs, v1.openDirs, "every view of a Pod shares its open folders");
  v1.locked = true;
  assert.equal(cache.locked, true, "a view writes through to the cache");
  v1.locked = false;
  v1.filePath = "/workspace/x";
  assert.equal(side.filePath, "", "the open file is the view's own");
  assert.equal(cache.filePath, undefined, "the cache holds no view state");
  assert.notEqual(view("T1", "p2").dirEntries, v1.dirEntries, "another Pod has its own cache");
  assert.deepEqual(Array.from(run("filesViewsOfPod")("p1")).map((w) => w.viewId).sort(), ["T0", "T1"]);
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

  // Different files in each, drawn per tile.
  va.filePath = "/workspace/a.md";
  vb.filePath = "/workspace/b.txt";
  run("syncFilesTiles")();
  assert.equal(A.host.innerHTML, "file=/workspace/a.md rows=a.md,b.txt");
  assert.equal(B.host.innerHTML, "file=/workspace/b.txt rows=a.md,b.txt");
  // Nothing changed: no re-render, only a layout sync.
  renders.length = 0;
  run("syncFilesTiles")();
  assert.deepEqual(renders, [], "an unchanged tile is not re-rendered");

  // The element-to-view lookup finds each tile's own view.
  const rowIn = (el) => ({ closest: (s) => (s === ".ws-files-host[data-files-view]" ? el.host : null) });
  assert.equal(run("filesViewForEl")(rowIn(A)), va);
  assert.equal(run("filesViewForEl")(rowIn(B)), vb);
  assert.equal(run("filesViewForEl")({ closest: () => null }), null, "outside a Files tile: no view");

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

  // ---- Lock purge (purgeLockedPodClientState's Files part): every view of the
  // Pod, the tiles' too, closes its file and selection.
  va.filePath = "/workspace/a.md";
  va.selectedPaths.add("/workspace/a.md");
  vb.filePath = "/workspace/b.txt";
  view("Z", "p1").filePath = "/workspace/b.txt";
  run("purgeLockedPodFiles")("p1");
  assert.equal(va.filePath, "", "a tile's view closes its file on lock");
  assert.equal(va.selectedPaths.size, 0, "a tile's selection is cleared on lock");
  assert.equal(vb.filePath, "");
  assert.equal(view("Z", "p1").filePath, "", "a view of a closed tile closes its file too");
  assert.equal(run("getWsPodCache")("p1").locked, true);
  run("getWsPodCache")("p1").locked = false;
  fetches.length = 0;
  run("syncFilesTiles")();
  await flush();

  // ---- A tile back in view on a folder deleted while it was hidden falls
  // back to the root's gallery.
  va.dirPath = "/workspace/old";
  gone.add("/workspace/old");
  run("syncFilesTiles")();
  await flush();
  assert.ok(fetches.includes("p1:/workspace/old"), "the missing folder is fetched again: " + fetches);
  assert.equal(va.dirPath, "/workspace", "a deleted folder sends the view back to the root");
  assert.ok(A.host.innerHTML.startsWith("file= "), A.host.innerHTML);

  // ---- A hidden tile is not drawn.
  const C = tileEl("C");
  C.host.closest = (s) => (s === "[hidden]" ? {} : null);
  reconcile(C, "p1");
  assert.equal(C.host.innerHTML, "", "a tile in a hidden branch is not drawn");

  // ---- Closing a tile forgets its views only, and stops watching its size.
  const roB = observers.filter((o) => !o.disconnected);
  assert.ok(roB.length >= 2, "each Files tile watches its size");
  run("disposeFilesTile")("B");
  assert.equal(observers.filter((o) => o.disconnected).length, 1, "B's ResizeObserver is disconnected");
  assert.ok(!run("filesTileHosts").has("B"));
  assert.ok(![...sb.state.filesViews.values()].some((w) => w.viewId === "B"), "B's views are gone");
  assert.ok([...sb.state.filesViews.values()].some((w) => w.viewId === "A"), "A's view stays");
  assert.ok(sb.state.workspaceByPod.has("p1"), "the Pod cache stays");

  // ---- A deleted Pod: its cache and every view of it go.
  view("A", "p2");
  pods.splice(1, 1);
  run("forgetFilesOfGonePods")();
  assert.ok(!sb.state.workspaceByPod.has("p2"), "a deleted Pod's cache goes");
  assert.ok(![...sb.state.filesViews.values()].some((w) => w.podId === "p2"), "a deleted Pod's views go");
  assert.ok(sb.state.workspaceByPod.has("p1") && [...sb.state.filesViews.values()].some((w) => w.podId === "p1"), "other Pods stay");
  pods.push({ id: "p2", slug: "infra" });

  // ---- Entry point: a Files tile beside the focused tile; locked asks to
  // unlock; a collapsed grid (narrow window) shows the new tile.
  sb.state.tileRoot = { type: "leaf", id: "L1", botId: "b1", podId: "p1" };
  sb.state.focusedTileId = "L1";
  run("openFilesTileForPod")("p1");
  const leaves = run("collectTileLeaves")(sb.state.tileRoot);
  const files = leaves.filter((l) => l.kind === "files");
  assert.equal(files.length, 1);
  assert.equal(files[0].podId, "p1");
  assert.equal(sb.state.focusedToolTileId, files[0].id, "the new tile is focused");
  assert.equal(calls.render, 1);
  assert.deepEqual(calls.narrow, [], "a wide grid shows every tile");
  run("openFilesTileForPod")("p1");
  assert.equal(run("collectTileLeaves")(sb.state.tileRoot).filter((l) => l.kind === "files").length, 2, "several Files tiles per Pod");
  locked.add("p2");
  run("openFilesTileForPod")("p2");
  assert.deepEqual(calls.unlock, ["p2"]);
  sb.collapsed = true;
  run("openFilesTileForPod")("p1");
  const filesNow = run("collectTileLeaves")(sb.state.tileRoot).filter((l) => l.kind === "files");
  assert.equal(filesNow.length, 3, "a collapsed grid gets the tile too");
  assert.deepEqual(calls.narrow, [filesNow[2].id], "and a narrow window shows it");
  // A tile whose adding tucks the tools away (it does not fit beside the
  // chats) is shown in their place.
  sb.collapsed = "tucked";
  run("openFilesTileForPod")("p1");
  const filesTucked = run("collectTileLeaves")(sb.state.tileRoot).filter((l) => l.kind === "files");
  assert.deepEqual(calls.narrow.slice(1), [filesTucked[3].id], "the tools tucked away: the new tile is shown");
  assert.deepEqual(calls.toast, []);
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

// Pod and view targeting from a Files tile: a tree drag never moves files
// between Pods; a desktop drop, the Delete key, Escape and the context menu
// act on the tile's own view and Pod, never on another tile's view.
func TestFilesTilesTargetingVM(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/app.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js: status = %d", rec.Code)
	}
	appJS := rec.Body.String()
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the Files tiles targeting VM test")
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
		slice("const WS_DRAG_MIME =", "const WORKSPACE_AUTOREFRESH_DEBOUNCE_MS"),
		slice("// Files state comes in two parts:", "function cancelWorkspaceAutoRefresh(ws)"),
		slice("function hasWsPathDrag(e)", "function clearChatWorkspaceDropHighlight()"),
		slice("function startWorkspaceTreeRowDrag(", "function wireWorkspaceDragDrop()"),
		slice("// The Files tile view a drag event is over", "function clearSidebarReorderHighlights()"),
		slice("function closeWorkspaceContextMenu()", "async function confirmWorkspaceDelete()"),
	}, "\n")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

// A small DOM: elements with classes, dataset, parents and a closest() that
// understands the compound selectors the Files code uses.
const attrName = (k) => "data-" + k.replace(/[A-Z]/g, (c) => "-" + c.toLowerCase());
function matchesCompound(el, sel) {
  const m = sel.trim().match(/^([a-z]+)?((?:[.#][\w-]+|\[[^\]]+\])*)$/i);
  if (!m) return false;
  if (m[1] && el.tagName !== m[1].toUpperCase()) return false;
  for (const part of m[2].match(/[.#][\w-]+|\[[^\]]+\]/g) || []) {
    if (part[0] === ".") { if (!el.classes.has(part.slice(1))) return false; }
    else if (part[0] === "#") { if (el.id !== part.slice(1)) return false; }
    else {
      const [, name, val] = part.match(/^\[([\w-]+)(?:="([^"]*)")?\]$/) || [];
      if (!name) return false;
      const attrs = {};
      for (const [k, v] of Object.entries(el.dataset)) attrs[attrName(k)] = String(v);
      if (!(name in attrs)) return false;
      if (val !== undefined && attrs[name] !== val) return false;
    }
  }
  return true;
}
function matches(el, selList) { return selList.split(",").some((s) => matchesCompound(el, s)); }
function mk(tag, cls, dataset, parent, id) {
  const el = {
    tagName: tag.toUpperCase(), id: id || "", classes: new Set(cls.split(" ").filter(Boolean)), dataset: dataset || {},
    parentNode: parent || null, children: [], innerHTML: "", isConnected: true, style: {},
    classList: { add: (...c) => c.forEach((x) => el.classes.add(x)), remove: (...c) => c.forEach((x) => el.classes.delete(x)), contains: (c) => el.classes.has(c) },
    closest(sel) { for (let cur = el; cur; cur = cur.parentNode) if (cur.matches && matches(cur, sel)) return cur; return null; },
    matches(sel) { return matches(el, sel); },
    contains(o) { for (let cur = o; cur; cur = cur.parentNode) if (cur === el) return true; return false; },
    querySelector(sel) { return el.querySelectorAll(sel)[0] || null; },
    querySelectorAll(sel) { const out = []; const walk = (n) => { for (const c of n.children) { if (matches(c, sel)) out.push(c); walk(c); } }; walk(el); return out; },
    focus() { sb.document.activeElement = el; },
    setAttribute() {}, getBoundingClientRect: () => ({ width: 180, height: 60 }), remove() {},
  };
  if (parent) parent.children.push(el);
  return el;
}
function filesHost(viewId, podId) {
  const tile = mk("section", "chat-tile tool-tile kind-files", { tileId: viewId, filesView: viewId });
  const host = mk("div", "ws-files-host files-tile-host", { filesView: viewId, viewPodId: podId }, tile);
  const rail = mk("div", "ws-tree-rail ws-tree-col", {}, host);
  const scroll = mk("div", "ws-tree-scroll", {}, rail);
  const dir = mk("button", "ws-tree-row ws-tree-dir", { path: "/workspace/docs", kind: "dir" }, scroll);
  const file = mk("button", "ws-tree-row ws-tree-file", { path: "/workspace/a.txt", kind: "file" }, scroll);
  // A folder's gallery (the folder preview): one image card, its name in the caption.
  const gallery = mk("div", "ws-gallery", {}, host);
  const card = mk("div", "ws-gallery-card is-image", { wsDragPath: "/workspace/docs/pic.png", wsDragKind: "file" }, gallery);
  const caption = mk("span", "ws-gallery-name", {}, mk("div", "ws-gallery-caption", {}, card));
  return { tile, host, dir, file, card, caption };
}

const pods = [{ id: "p1", slug: "web" }, { id: "p2", slug: "infra" }];
const calls = { move: [], upload: [], modal: [], cleared: [] };
const sb = {
  state: { pods, workspaceByPod: new Map(), filesViews: new Map() },
  document: { activeElement: null, body: { appendChild() {} }, createElement: (tag) => mk(tag, ""), querySelectorAll: () => [], addEventListener() {}, removeEventListener() {} },
  window: { innerWidth: 1280, innerHeight: 800, addEventListener() {}, removeEventListener() {} },
  storageGet: () => null, clampWorkspaceGalleryZoom: (n) => n, loadPersistedOpenDirsForPod: () => [],
  selectedPod: () => pods[0],
  isPodLocked: () => false,
  canMutatePodWorkspace: (pod) => Boolean(pod),
  isValidWorkspaceTreeMoveDrop: () => true,
  isValidSelectableWorkspacePath: (p) => typeof p === "string" && p.startsWith("/workspace/"),
  normalizeWorkspaceDirPath: (p) => p,
  dedupeWorkspaceDescendantPaths: (p) => p,
  getVisibleWorkspaceTreePaths: () => [],
  parentDir: (p) => p.slice(0, p.lastIndexOf("/")) || "/workspace",
  clearChatWorkspaceDropHighlight() {},
  openWorkspaceMoveModal: (pod, paths, dest, view) => calls.move.push({ podId: pod.id, dest, viewId: view && view.viewId }),
  uploadDroppedItemsToWorkspace: (pod, dir, opts) => calls.upload.push({ podId: pod && pod.id, dir, viewId: opts.view && opts.view.viewId }),
  openModal: (title) => calls.modal.push(title),
  clearWorkspaceTreeSelection: (ws) => calls.cleared.push(ws.viewId + "@" + ws.podId),
  isModalOpen: () => false,
  renderWorkspaceTree() {}, renderWorkspacePane() {}, renderWorkspaceViewer() {},
  renderWorkspacePaneIfVisible() {}, renderWorkspaceTreeIfVisible() {}, renderWorkspaceViewerIfVisible() {},
  esc: (s) => String(s), escAttr: (s) => String(s),
  wsContextMenuDomContains: () => false, resolveWsContextMenuScrollAnchor: () => null,
};
vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
const run = (src) => vm.runInContext(src, sb);
const side = filesHost("U", "p1");
const T = filesHost("T", "p2");
run("filesTileHosts").set("T", T.host);
run("filesTileHosts").set("U", side.host);
const tileView = run("getFilesView")("T", "p2");
const sideView = run("getFilesView")("U", "p1");
const dt = (types, extra = {}) => Object.assign({ types, getData: () => "", dropEffect: "", files: [], items: [] }, extra);
const ev = (target, dataTransfer, extra = {}) => Object.assign({ target, dataTransfer, defaultPrevented: false, preventDefault() { this.defaultPrevented = true; }, stopPropagation() {} }, extra);
const MOVE = run("WS_TREE_MOVE_MIME");

// ---- Drag-move: refused between Pods, offered within the tile's Pod.
run('wsTreeDrag = { podId: "p1", paths: ["/workspace/a.txt"] }');
let e = ev(T.dir, dt([MOVE]));
assert.equal(run("handleWorkspaceTreeMoveDragOver")(e, T.host), false, "a row of p1 over a p2 tile: no move");
assert.equal(e.dataTransfer.dropEffect, "none");
assert.equal(e.defaultPrevented, false);
e = ev(T.dir, dt([MOVE]));
assert.equal(run("handleWorkspaceTreeMoveDrop")(e, T.host), false, "a drop between Pods is refused");
assert.deepEqual(calls.move, []);
run('wsTreeDrag = { podId: "p2", paths: ["/workspace/a.txt"] }');
e = ev(T.dir, dt([MOVE]));
assert.equal(run("handleWorkspaceTreeMoveDragOver")(e, T.host), true, "same Pod: the move is offered");
assert.equal(e.dataTransfer.dropEffect, "move");
e = ev(T.dir, dt([MOVE]));
assert.equal(run("handleWorkspaceTreeMoveDrop")(e, T.host), true);
assert.deepEqual(calls.move, [{ podId: "p2", dest: "/workspace/docs", viewId: "T" }], "the move modal is the tile's Pod and view");
run("wsTreeDrag = null");

// ---- Desktop files dropped on the tile go to its Pod and view.
e = ev(T.dir, dt(["Files"]));
run("handleFilesTileDrop")(e, T.tile);
assert.deepEqual(calls.upload, [{ podId: "p2", dir: "/workspace/docs", viewId: "T" }]);

// ---- Delete key in the tile's tree: the delete modal is the tile's Pod and view.
tileView.selectedPaths = new Set(["/workspace/a.txt"]);
sb.document.activeElement = T.file;
e = ev(T.file, null, { key: "Delete" });
assert.equal(run("handleWorkspaceTreeKeydown")(e), true, "Delete in a tile opens the delete modal");
assert.equal(run("pendingWsModalOp").podId, "p2", "the delete modal deletes in the tile's Pod");
assert.equal(run("pendingWsModalOp").view, tileView, "and refreshes from the tile's view");
assert.deepEqual(Array.from(run("pendingWsModalOp").paths), ["/workspace/a.txt"]);
run("pendingWsModalOp = null");

// ---- Escape clears the tile's selection, not another tile's.
sideView.selectedPaths = new Set(["/workspace/x"]);
e = ev(T.file, null, { key: "Escape" });
assert.equal(run("handleWorkspaceTreeKeydown")(e), true);
assert.deepEqual(calls.cleared, ["T@p2"]);

// ---- Context menu on a tile row: the tile's view and Pod.
tileView.selectedPaths = new Set();
e = ev(T.file, null, { clientX: 10, clientY: 10 });
assert.equal(run("handleWorkspaceTreeContextMenu")(e), true);
const menu = run("activeWsContextMenu");
assert.equal(menu.podId, "p2");
assert.equal(menu.view, tileView, "the context menu acts on the tile's view");
assert.deepEqual(Array.from(menu.paths), ["/workspace/a.txt"]);
assert.ok(tileView.selectedPaths.has("/workspace/a.txt") && !sideView.selectedPaths.has("/workspace/a.txt"), "the right-click selects in the tile only");
run("closeWorkspaceContextMenu()");

// ---- Context menu on a gallery card (folder preview): the same menu, for the card's entry.
e = ev(T.caption, null, { clientX: 20, clientY: 20 });
assert.equal(run("handleWorkspaceTreeContextMenu")(e), true, "a right-click on a gallery card opens the menu");
assert.equal(e.defaultPrevented, true, "and the browser's own menu is suppressed");
const cardMenu = run("activeWsContextMenu");
assert.equal(cardMenu.podId, "p2");
assert.equal(cardMenu.view, tileView);
assert.deepEqual(Array.from(cardMenu.paths), ["/workspace/docs/pic.png"], "the card's entry alone is selected");
assert.match(cardMenu.el.innerHTML, /ws-ctx-rename/);
assert.match(cardMenu.el.innerHTML, /ws-ctx-delete/);
run("closeWorkspaceContextMenu()");
console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Files tiles targeting VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
