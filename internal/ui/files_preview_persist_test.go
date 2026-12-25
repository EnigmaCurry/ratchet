package ui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// A Files tile remembers the file its preview shows (backlog #104), run in a
// VM with the real app.js code: the leaf's `file` is reopened when the tile is
// mounted again (a reload or a workspace switch) only while it shows the Pod
// the file was opened in; opening and closing a file updates the leaf and
// saves the layout, and the path survives the stored layout's round trip; a
// stored file that is gone is dropped with a quiet note and the tile shows its
// tree; a locked Pod keeps the path and opens it again after the unlock.
func TestFilesTilePreviewPersistVM(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/app.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js: status = %d", rec.Code)
	}
	appJS := rec.Body.String()
	for _, want := range []string{
		"restoreFilesTilePreview(ws, pod);\n  syncFilesTilePreviewLeaf(ws);",
		"handleFailedFilesTilePreviewRestore(ws, filePath, e);",
		"rearmParkedFilesTilePreviews(\"*\");",
		"if (prevQuarantined && !p.image_quarantined) rearmParkedFilesTilePreviews(\"image\", podId);",
		"view._previewRestored = false;",
	} {
		if !strings.Contains(appJS, want) {
			t.Errorf("app.js missing %q", want)
		}
	}

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the Files preview VM test")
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
		slice("async function loadWorkspaceFile(", "// ---- Debounced event-driven workspace auto-refresh"),
		slice("function isAnyFilesViewVisibleForPod(podId)", "function workspaceEntriesSignature(entries)"),
		slice("// ---- Files tiles ----", "function renderMain("),
		slice("// A Pod locked: its Files cache drops", "function applyUnlockedPodState(podId, res)"),
		slice("async function ensureWorkspaceDir(", "async function toggleWorkspaceFolder("),
		slice("function handlePodVMStatus(ev)", "function handleCheckpointCreated(ev)"),
		slice("async function restoreLiveStateAfterReconnect()", "\n}\n") + "\n}\n",
		// refreshPods up to its Pod list's handling (the rest is selection).
		slice("async function refreshPods() {", "  // On initial boot, a `#/bot/<id>` deep link") + "}\n",
		"const normalizeWorkspaceDirPath = (p) => p;",
	}, "\n")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const pods = [{ id: "p1", slug: "web" }, { id: "p2", slug: "infra" }];
const locked = new Set();
const views = [];
const gone = new Set(["/workspace/gone.md"]);
// Paths whose view request fails some other way: path -> [status, message].
const failing = new Map();
const httpError = (status, message) => Object.assign(new Error(message), { status });
const timers = new Map();
let timerSeq = 0;
const fireTimer = (id) => { const t = timers.get(id); timers.delete(id); t.fn(); };
const calls = { toast: [], persist: 0 };
const listing = (dir) => [{ name: "a.md", path: dir + "/a.md", is_dir: false, size: 1 }];
const sb = {
  state: { pods, workspaceByPod: new Map(), filesViews: new Map(), streams: new Map(), tileRoot: null, focusedTileId: "", focusedToolTileId: "" },
  activeWsContextMenu: null,
  storageGet: () => null,
  clampWorkspaceGalleryZoom: (n) => n,
  loadPersistedOpenDirsForPod: () => [],
  persistOpenDirsForPod() {}, pruneOpenDir() {},
  isPodLocked: (p) => Boolean(p && (locked.has(p.id) || p.locked)),
  fetchWorkspaceDir: (podId, dir) => Promise.resolve(listing(dir)),
  api: (url) => {
    if (url === "/api/pods") return Promise.resolve(JSON.parse(JSON.stringify(sb.podList)));
    const m = /^\/api\/pods\/([^/]+)\/workspace\/view\?path=(.*)$/.exec(url);
    const podId = decodeURIComponent(m[1]), path = decodeURIComponent(m[2]);
    views.push(podId + ":" + path);
    if (gone.has(path)) return Promise.reject(httpError(404, "404 Not Found: no such file"));
    if (failing.has(path)) {
      const [status, message] = failing.get(path);
      return Promise.reject(status ? httpError(status, message) : new TypeError(message));
    }
    return Promise.resolve({ path, name: path.split("/").pop(), kind: "text", content: "x" });
  },
  normalizeAnchorInput: (a) => a,
  parentDir: (p) => p.slice(0, p.lastIndexOf("/")) || "/workspace",
  applyViewerRetargetInPlace: () => false,
  workspacePreviewUnchanged: () => false,
  ResizeObserver: class { observe() {} disconnect() {} },
  wsSignature: (pod, ws) => JSON.stringify([pod.id, Boolean(ws.locked || locked.has(pod.id)), ws.hydratedTree, ws.filePath, ws.fileLoading, Boolean(ws.file)]),
  renderWorkspacePane: (pod, ws) => {
    const h = sb.filesViewHost(ws);
    if (!h) return;
    h.dataset.podId = pod.id;
    h.dataset.signature = sb.wsSignature(pod, ws);
    h.innerHTML = locked.has(pod.id) || ws.locked ? "LOCKED" : "file=" + ws.filePath + (ws.file ? " loaded" : "");
  },
  renderWorkspaceTree: (pod, ws) => sb.renderWorkspacePane(pod, ws),
  renderWorkspaceViewer: (pod, ws) => sb.renderWorkspacePane(pod, ws),
  closeWorkspaceFile: (ws) => { ws.filePath = ""; ws.dirPath = ""; ws.file = null; ws.fileError = ""; ws.fileDeleted = false; },
  closeWorkspaceContextMenu() {},
  cancelWorkspaceAutoRefresh() {},
  flushWorkspaceAutoRefresh() {},
  openWorkspaceTarget: (podId, path, opts) => { calls.dirOpened = (calls.dirOpened || []).concat(podId + ":" + path); opts.view.dirPath = path; sb.renderFilesViewPaneIfVisible(opts.view); },
  isDemoMode: () => false,
  syncFilesViewLayoutFor() {},
  requestAnimationFrame: (fn) => fn(),
  // Timers are recorded, never run by themselves: fireTimer runs one.
  setTimeout: (fn, ms) => { const id = ++timerSeq; timers.set(id, { fn, ms }); return id; },
  clearTimeout: (id) => { timers.delete(id); },
  toast: (m, kind) => calls.toast.push([m, kind || ""]),
  getTileElById: () => null,
  persistTileLayout() { calls.persist++; },
  renderMain() {},
  // handlePodVMStatus's other parts (an unlock or lock over SSE).
  $: () => null, podTop: { podId: null }, renderSidebar() {}, renderHeader() {}, sendPresence() {}, selectedPod: () => null, syncPodSettingsHints() {},
  purgeLockedPodClientState: (podId) => sb.purgeLockedPodFiles(podId),
  terminalCtrlsForPod: () => [], teardownPodPreviewsForLock() {}, disposePodTerminals() {},
  terminalTileHost: () => null, renderTerminalLocked() {}, updateGlobalAutoLockBannerSlot() {},
  getVisibleTileLeaves: () => [], resolveLeafBotAndPod: () => ({}), updateTileBanner() {},
  syncAutoLockWarnings() {}, fetchPodServices: async () => {}, syncPodTerminalsOnVMStatus() {},
  syncWorkspacePane: () => sb.syncFilesTiles(),
  podPreviewCtrls: new Map(),
  // restoreLiveStateAfterReconnect's other parts (an SSE reconnect).
  sseRestoring: false, pruneStaleTtsQueue() {}, isDisconnectModalVisible: () => false, renderDisconnectModal() {},
  hideDisconnectModal() {}, syncLatestPill() {}, scheduleWorkspaceAutoRefresh() {},
  refreshMeSilent: async () => {}, refreshAccountLLMCache: async () => {},
  // refreshPods's other parts; podList is what /api/pods answers.
  withEvents: async (ask) => ({ answer: await ask(), events: new Map() }), takeListedBots() {},
  podList: null, forgetFilesOfGonePods() {}, forgetPreviewOfGonePods() {}, applyBotState() {},
  nestedTasks: () => [], fetchMissingPodServices() {}, syncOnResume: async () => {}, refreshLogs: async () => {},
  schedulePodServiceLogs() {},
  paintPodServicesPanel() {},
};
vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
const run = (src) => vm.runInContext(src, sb);
const flush = async () => { for (let i = 0; i < 8; i++) await new Promise((r) => setImmediate(r)); };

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
const same = (a, b, msg) => assert.deepEqual(a === undefined ? a : JSON.parse(JSON.stringify(a)), b, msg);
const leafOf = (id) => run("findTileLeafById")(sb.state.tileRoot, id);
const reconcile = (el, podId) => run("reconcileFilesTileEl")(el, leafOf(el.dataset.tileId), pods.find((p) => p.id === podId) || null);
const view = (id, podId) => run("getFilesView")(id, podId);
// The layout as a reload reads it back: stored JSON, cleaned.
const reload = () => {
  const stored = JSON.stringify({ tileRoot: sb.state.tileRoot });
  sb.state.tileRoot = run("sanitizeTileTreeFromJSON")(JSON.parse(stored).tileRoot);
  sb.state.filesViews.clear();
  sb.state.workspaceByPod.clear();
  run("filesTileHosts").clear();
};

(async () => {
  // A stored layout: F pinned to p1 showed a.md; G follows and last showed
  // b.txt of p1; H showed a file that is gone since.
  sb.state.tileRoot = run("sanitizeTileTreeFromJSON")({
    type: "split", id: "s1", dir: "horizontal", ratio: 0.5,
    a: { type: "leaf", id: "F", kind: "files", podId: "p1", file: { podId: "p1", path: "/workspace/a.md" } },
    b: { type: "split", id: "s2", dir: "vertical", ratio: 0.5,
      a: { type: "leaf", id: "G", kind: "files", podId: "p2", follow: true, file: { podId: "p1", path: "/workspace/b.txt" } },
      b: { type: "leaf", id: "H", kind: "files", podId: "p1", file: { podId: "p1", path: "/workspace/gone.md" } } },
  });
  same(leafOf("F").file, { podId: "p1", path: "/workspace/a.md" }, "the path survives the layout's cleaning");

  // ---- Reopened on mount.
  const F = tileEl("F");
  reconcile(F, "p1");
  await flush();
  assert.deepEqual(views, ["p1:/workspace/a.md"], "F's stored file is opened again");
  assert.equal(view("F", "p1").filePath, "/workspace/a.md");
  assert.equal(F.host.innerHTML, "file=/workspace/a.md loaded");
  assert.equal(calls.persist, 0, "reopening the stored file saves nothing");

  // ---- Pod mismatch: G shows p2 now; b.txt of p1 is never opened there.
  const G = tileEl("G");
  views.length = 0;
  reconcile(G, "p2");
  await flush();
  assert.deepEqual(views, [], "a path of p1 is not opened against p2");
  assert.equal(view("G", "p2").filePath, "");
  same(leafOf("G").file, { podId: "p1", path: "/workspace/b.txt" }, "p1's file is kept while G shows p2");
  assert.equal(calls.persist, 0);
  // Back on p1, G opens it.
  reconcile(G, "p1");
  await flush();
  assert.deepEqual(views, ["p1:/workspace/b.txt"]);
  assert.equal(view("G", "p1").filePath, "/workspace/b.txt");

  // ---- A stored file that is gone: dropped quietly, the tile shows its tree.
  const H = tileEl("H");
  views.length = 0;
  reconcile(H, "p1");
  await flush();
  assert.deepEqual(views, ["p1:/workspace/gone.md"]);
  const vh = view("H", "p1");
  assert.equal(vh.filePath, "", "the gone file is closed");
  assert.equal(vh.fileError, "", "no error is shown in the tile");
  assert.equal(H.host.innerHTML, "file=");
  assert.equal(leafOf("H").file, undefined, "the stale path is dropped");
  assert.equal(calls.persist, 1, "and the layout saved without it");
  assert.equal(calls.toast.length, 1);
  assert.match(calls.toast[0][0], /gone\.md/);
  assert.equal(calls.toast[0][1], "", "a quiet note, not an error");

  // ---- Opening a file stores it; the stored layout carries it.
  calls.persist = 0;
  await run("loadWorkspaceFile")(vh, "/workspace/a.md");
  same(leafOf("H").file, { podId: "p1", path: "/workspace/a.md" });
  assert.ok(calls.persist >= 1, "opening a file saves the layout");
  const stored = JSON.parse(JSON.stringify(sb.state.tileRoot));
  assert.deepEqual(stored.b.b.file, { podId: "p1", path: "/workspace/a.md" });
  assert.equal(JSON.stringify(stored).includes('"content"'), false, "no file contents in the layout");
  // Opening a file in G's p2 view moves G's stored file to p2.
  reconcile(G, "p2");
  await run("loadWorkspaceFile")(view("G", "p2"), "/workspace/c.md");
  same(leafOf("G").file, { podId: "p2", path: "/workspace/c.md" });

  // ---- Closing the file forgets it.
  calls.persist = 0;
  sb.closeWorkspaceFile(vh);
  run("renderFilesViewPaneIfVisible")(vh);
  assert.equal(leafOf("H").file, undefined, "a closed file is forgotten");
  assert.equal(calls.persist, 1);

  // ---- Round trip through a reload: F and G reopen what they showed.
  reload();
  views.length = 0;
  const F2 = tileEl("F"), G2 = tileEl("G"), H2 = tileEl("H");
  reconcile(F2, "p1");
  reconcile(G2, "p2");
  reconcile(H2, "p1");
  await flush();
  assert.deepEqual(views.sort(), ["p1:/workspace/a.md", "p2:/workspace/c.md"]);
  assert.equal(view("H", "p1").filePath, "", "H had closed its file");

  // ---- Locked: the tile shows the lock screen and keeps the path; after the
  // unlock the file opens again.
  locked.add("p1");
  run("purgeLockedPodFiles")("p1");
  run("syncFilesTiles")();
  assert.equal(F2.host.innerHTML, "LOCKED");
  assert.equal(view("F", "p1").filePath, "");
  same(leafOf("F").file, { podId: "p1", path: "/workspace/a.md" }, "a lock keeps the stored path");
  locked.delete("p1");
  run("resetUnlockedWorkspaceState")("p1");
  views.length = 0;
  run("syncFilesTiles")();
  await flush();
  run("syncFilesTiles")();
  await flush();
  assert.ok(views.includes("p1:/workspace/a.md"), "the file opens again after the unlock: " + views);
  assert.equal(view("F", "p1").filePath, "/workspace/a.md");

  // ---- Locked and unlocked over SSE (another tab or a phone unlocks it):
  // the file is closed while locked and opens again, its path kept.
  const vmStatus = (lockedNow) => run("handlePodVMStatus")({ pod_id: "p1", payload: { pod_id: "p1", locked: lockedNow } });
  vmStatus(true);
  assert.equal(F2.host.innerHTML, "LOCKED");
  assert.equal(view("F", "p1").filePath, "");
  same(leafOf("F").file, { podId: "p1", path: "/workspace/a.md" }, "an SSE lock keeps the stored path");
  views.length = 0;
  calls.persist = 0;
  vmStatus(false);
  await flush();
  run("syncFilesTiles")();
  await flush();
  assert.ok(views.includes("p1:/workspace/a.md"), "the file opens again after an SSE unlock: " + views);
  assert.equal(view("F", "p1").filePath, "/workspace/a.md");
  same(leafOf("F").file, { podId: "p1", path: "/workspace/a.md" }, "and its path is still stored");
  assert.equal(calls.persist, 0, "nothing was dropped and saved");

  // ---- A passing failure (server error, proxy, network, expired session)
  // keeps the stored path, says nothing, and is tried again later.
  for (const [status, message, name] of [
    [500, "500 Internal Server Error: sandbox error", "r500.md"],
    // A path whose name says "directory" or "locked": the status decides.
    [500, "500 Internal Server Error: sandbox: read /workspace/directory.md failed (exit 1): locked", "directory.md"],
    [503, "503 Service Unavailable", "r503.md"],
    [0, "NetworkError when attempting to fetch resource.", "r0.md"],
  ]) {
    const id = "R" + name.replace(/\W/g, "");
    const path = "/workspace/" + name;
    failing.set(path, [status, message]);
    sb.state.tileRoot = { type: "split", id: "s-" + id, dir: "horizontal", ratio: 0.5, a: sb.state.tileRoot,
      b: run("createToolTileLeaf")("files", "p1", { id, file: { podId: "p1", path } }) };
    const el = tileEl(id);
    calls.toast.length = 0;
    calls.persist = 0;
    views.length = 0;
    reconcile(el, "p1");
    await flush();
    assert.deepEqual(views, ["p1:" + path], status + ": the stored file was tried");
    same(leafOf(id).file, { podId: "p1", path }, status + ": the path is kept");
    assert.equal(calls.persist, 0, status + ": nothing saved");
    assert.deepEqual(calls.toast, [], status + ": no note");
    const rv = view(id, "p1");
    assert.equal(rv.filePath, "", status + ": the view is closed quietly");
    assert.equal(rv.fileError, "");
    // Within the back-off a sync does not ask again.
    views.length = 0;
    run("syncFilesTiles")();
    await flush();
    assert.deepEqual(views.filter((v) => v.endsWith(path)), [], status + ": no retry within the back-off");
    assert.equal(rv.dirPath, "", status + ": not taken for a folder");
    assert.equal(rv.locked, false, status + ": not taken for a lock");
    // A one-shot timer at the retry time reopens it on an idle page (the
    // server is back by then), with no render in between.
    assert.equal(rv._previewRetryDelay, 5000, status + ": first back-off");
    const tid = rv._previewRetryTimer;
    assert.ok(tid && timers.has(tid), status + ": a retry timer is set");
    assert.equal(timers.get(tid).ms, 5000);
    failing.delete(path);
    fireTimer(tid);
    await flush();
    assert.ok(views.includes("p1:" + path), status + ": retried by the timer: " + views);
    assert.equal(rv.filePath, path);
    same(leafOf(id).file, { podId: "p1", path });
    assert.equal(rv._previewRetryDelay, 0, status + ": a reopen resets the back-off");
  }

  // ---- An expired session (401), a refused access (403) or an image known
  // to await approval (409 on a quarantined Pod) does not pass by itself: the
  // path is kept, no retry timer is set, syncs do not ask again, and the
  // reopen waits for the change that ends it (a re-login, an approval, or an
  // SSE reconnect, which re-arms every parked reopen).
  let parkSeq = 0;
  for (const [status, message, reason, rearm, before] of [
    [401, "401 Unauthorized", "auth", () => run("rearmParkedFilesTilePreviews")("auth")],
    [403, "403 Forbidden", "access", () => run("restoreLiveStateAfterReconnect")()],
    [409, "Pod image awaiting approval (reconnect)", "image", () => run("restoreLiveStateAfterReconnect")(),
      () => { pods[0].vm_status = { image_quarantined: true }; }],
    [409, "This Pod's custom sandbox image is awaiting admin approval.", "image", () => {
      // Still awaiting: stays parked.
      run("handlePodVMStatus")({ pod_id: "p1", payload: { pod_id: "p1", locked: false, image_quarantined: true } });
      assert.equal(views.filter((v) => v.endsWith(".park409.md")).length, 1, "409: still awaiting, no retry");
      run("handlePodVMStatus")({ pod_id: "p1", payload: { pod_id: "p1", locked: false, image_quarantined: false } });
    }, () => { pods[0].vm_status = { image_quarantined: true }; }],
  ]) {
    const id = "P" + status + "-" + (++parkSeq);
    const path = "/workspace/.park" + status + ".md";
    if (before) before();
    failing.set(path, [status, message]);
    sb.state.tileRoot = { type: "split", id: "s-" + id, dir: "horizontal", ratio: 0.5, a: sb.state.tileRoot,
      b: run("createToolTileLeaf")("files", "p1", { id, file: { podId: "p1", path } }) };
    calls.toast.length = 0;
    calls.persist = 0;
    views.length = 0;
    const timersBefore = timers.size;
    reconcile(tileEl(id), "p1");
    await flush();
    const pv = view(id, "p1");
    assert.deepEqual(views, ["p1:" + path], status + ": tried once");
    assert.equal(pv._previewParked, reason, status + ": parked");
    assert.equal(pv._previewRetryTimer, 0, status + ": no retry timer");
    assert.equal(timers.size, timersBefore, status + ": no timer at all");
    same(leafOf(id).file, { podId: "p1", path }, status + ": the path is kept");
    assert.equal(calls.persist, 0, status + ": nothing saved");
    assert.deepEqual(calls.toast, [], status + ": no note");
    assert.equal(pv.filePath, "", status + ": the view is closed quietly");
    // Syncs and renders do not ask again, however long it waits.
    pv._previewRetryAt = 0;
    run("syncFilesTiles")();
    run("syncFilesTiles")();
    await flush();
    assert.equal(views.length, 1, status + ": no retry at later syncs");
    // Another reason's change does not wake it.
    for (const other of ["auth", "image", "access"]) if (other !== reason) run("rearmParkedFilesTilePreviews")(other);
    await flush();
    assert.equal(views.length, 1, status + ": another change does not wake it");
    // The change that ends it reopens the file.
    failing.delete(path);
    rearm();
    await flush();
    assert.ok(views.includes("p1:" + path), status + ": reopened after the change: " + views);
    assert.equal(pv.filePath, path);
    assert.equal(pv._previewParked, "");
    same(leafOf(id).file, { podId: "p1", path });
  }

  // ---- A 409 on a Pod not known to be quarantined (encrypted Pods
  // unavailable, say) is not parked: it backs off like any passing failure,
  // and a pod_vm_status saying "not quarantined" (which that failure also
  // sends) does not ask again: no fetch loop.
  {
    pods[0].vm_status = { image_quarantined: false };
    const path = "/workspace/.enc409.md";
    failing.set(path, [409, "409 Conflict: encrypted Pods are unavailable"]);
    sb.state.tileRoot = { type: "split", id: "s-L", dir: "horizontal", ratio: 0.5, a: sb.state.tileRoot,
      b: run("createToolTileLeaf")("files", "p1", { id: "L", file: { podId: "p1", path } }) };
    views.length = 0;
    reconcile(tileEl("L"), "p1");
    await flush();
    const lv = view("L", "p1");
    assert.deepEqual(views, ["p1:" + path], "loop: tried once");
    assert.ok(!lv._previewParked, "loop: not parked on an unknown 409");
    assert.equal(lv._previewRetryDelay, 5000, "loop: the normal back-off");
    assert.ok(lv._previewRetryTimer && timers.has(lv._previewRetryTimer), "loop: a retry timer is set");
    for (let i = 0; i < 5; i++) {
      run("handlePodVMStatus")({ pod_id: "p1", payload: { pod_id: "p1", locked: false, image_quarantined: false } });
      await flush();
    }
    assert.equal(views.length, 1, "loop: a not-quarantined status does not refetch: " + views);
    // The timer's retry fails again: the back-off doubles, still no park.
    fireTimer(lv._previewRetryTimer);
    await flush();
    run("handlePodVMStatus")({ pod_id: "p1", payload: { pod_id: "p1", locked: false, image_quarantined: false } });
    await flush();
    assert.equal(views.length, 2, "loop: only the timer asked again");
    assert.equal(lv._previewRetryDelay, 10000, "loop: the back-off doubles");
    failing.delete(path);
    fireTimer(lv._previewRetryTimer);
    await flush();
    assert.equal(lv.filePath, path, "loop: reopened once the server answers");
    // A reopen parked on the image re-arms only when the Pod goes from
    // quarantined to not: a status that merely says "not quarantined" again
    // does not ask.
    failing.set(path, [409, "409 Conflict"]);
    sb.closeWorkspaceFile(lv);
    lv._previewRestored = false;
    lv._previewParked = "image";
    views.length = 0;
    run("handlePodVMStatus")({ pod_id: "p1", payload: { pod_id: "p1", locked: false, image_quarantined: false } });
    await flush();
    assert.deepEqual(views, [], "loop: no transition, no re-arm");
    assert.equal(lv._previewParked, "image");
    failing.delete(path);
    run("handlePodVMStatus")({ pod_id: "p1", payload: { pod_id: "p1", locked: false, image_quarantined: true } });
    run("handlePodVMStatus")({ pod_id: "p1", payload: { pod_id: "p1", locked: false, image_quarantined: false } });
    await flush();
    assert.deepEqual(views, ["p1:" + path], "loop: the approval re-arms it");
    assert.equal(lv.filePath, path);
  }

  // ---- A file opened by hand while a reopen is parked is stored and ends
  // the park.
  {
    const path = "/workspace/.parkhand.md";
    failing.set(path, [401, "401 Unauthorized"]);
    sb.state.tileRoot = { type: "split", id: "s-K", dir: "horizontal", ratio: 0.5, a: sb.state.tileRoot,
      b: run("createToolTileLeaf")("files", "p1", { id: "K", file: { podId: "p1", path } }) };
    reconcile(tileEl("K"), "p1");
    await flush();
    const kv = view("K", "p1");
    assert.equal(kv._previewParked, "auth");
    calls.persist = 0;
    await run("loadWorkspaceFile")(kv, "/workspace/a.md");
    same(leafOf("K").file, { podId: "p1", path: "/workspace/a.md" }, "a by-hand open while parked is stored");
    assert.ok(calls.persist >= 1, "and the layout saved");
    assert.equal(kv._previewParked, "", "the park is over");
    // A later re-login does not reopen the old path over it.
    views.length = 0;
    run("rearmParkedFilesTilePreviews")("*");
    await flush();
    assert.deepEqual(views.filter((v) => v.endsWith(path)), [], "the old path is not reopened");
    assert.equal(kv.filePath, "/workspace/a.md");
    failing.delete(path);
  }

  // ---- The back-off grows on repeated failures, and a lock resets it.
  {
    const path = "/workspace/flaky.md";
    failing.set(path, [502, "502 Bad Gateway"]);
    sb.state.tileRoot = { type: "split", id: "s-B", dir: "horizontal", ratio: 0.5, a: sb.state.tileRoot,
      b: run("createToolTileLeaf")("files", "p1", { id: "B", file: { podId: "p1", path } }) };
    reconcile(tileEl("B"), "p1");
    await flush();
    const bv = view("B", "p1");
    assert.equal(bv._previewRetryDelay, 5000);
    fireTimer(bv._previewRetryTimer);
    await flush();
    assert.equal(bv._previewRetryDelay, 10000, "a second failure doubles the back-off");
    const pending = bv._previewRetryTimer;
    run("handlePodVMStatus")({ pod_id: "p1", payload: { pod_id: "p1", locked: true } });
    assert.equal(bv._previewRetryDelay, 0, "a lock resets the back-off");
    assert.ok(!timers.has(pending), "and clears the retry timer");
    run("handlePodVMStatus")({ pod_id: "p1", payload: { pod_id: "p1", locked: false } });
    await flush();
    run("syncFilesTiles")();
    await flush();
    assert.equal(bv._previewRetryDelay, 5000, "after the unlock the back-off starts afresh");
    // A file opened by hand clears the waiting retry.
    const waiting = bv._previewRetryTimer;
    await run("loadWorkspaceFile")(bv, "/workspace/a.md");
    assert.ok(!timers.has(waiting), "a by-hand open clears the retry timer");
    assert.equal(bv._previewRetryAt, 0);
    same(leafOf("B").file, { podId: "p1", path: "/workspace/a.md" });
    // Closing the tile clears a waiting retry too.
    bv.filePath = "";
    bv._previewRestored = false;
    sb.state.tileRoot = run("pruneTileTree")(sb.state.tileRoot, (l) => (l.id === "B" ? { ...l, file: { podId: "p1", path } } : l));
    run("syncFilesTiles")();
    await flush();
    const left = bv._previewRetryTimer;
    assert.ok(left && timers.has(left), "a retry is waiting");
    run("disposeFilesTile")("B");
    assert.ok(!timers.has(left), "closing the tile clears its retry timer");
    failing.delete(path);
  }

  // ---- A 404 whose message says "directory" is still a file that is gone.
  {
    const path = "/workspace/old-directory-notes.md";
    gone.add(path);
    sb.state.tileRoot = { type: "split", id: "s-N", dir: "horizontal", ratio: 0.5, a: sb.state.tileRoot,
      b: run("createToolTileLeaf")("files", "p1", { id: "N", file: { podId: "p1", path } }) };
    calls.toast.length = 0;
    reconcile(tileEl("N"), "p1");
    await flush();
    assert.equal(leafOf("N").file, undefined, "a 404 drops the path");
    assert.equal(calls.toast.length, 1, "with the quiet note");
    assert.equal(view("N", "p1").dirPath, "", "not opened as a folder");
  }

  // ---- A modal unlock resets twice: the stored file is fetched once.
  {
    run("purgeLockedPodFiles")("p1");
    views.length = 0;
    run("resetUnlockedWorkspaceState")("p1");
    run("syncFilesTiles")();
    await flush();
    const first = views.filter((v) => v === "p1:/workspace/a.md").length;
    assert.ok(first >= 1, "the first reset reopens the stored file");
    run("resetUnlockedWorkspaceState")("p1");
    run("syncFilesTiles")();
    await flush();
    assert.equal(views.filter((v) => v === "p1:/workspace/a.md").length, first, "the second reset does not fetch it again");
    assert.equal(view("F", "p1").filePath, "/workspace/a.md", "and it stays open");
  }

  // ---- A stored path that has become a folder opens in the tree.
  failing.set("/workspace/now-a-dir", [400, "400 Bad Request: path is a directory"]);
  sb.state.tileRoot = { type: "split", id: "s-D", dir: "horizontal", ratio: 0.5, a: sb.state.tileRoot,
    b: run("createToolTileLeaf")("files", "p1", { id: "D", file: { podId: "p1", path: "/workspace/now-a-dir" } }) };
  calls.toast.length = 0;
  reconcile(tileEl("D"), "p1");
  await flush();
  assert.deepEqual(calls.dirOpened, ["p1:/workspace/now-a-dir"], "the folder is opened in the tree");
  assert.equal(view("D", "p1").dirPath, "/workspace/now-a-dir");
  assert.deepEqual(calls.toast, [], "no note for a folder");
  assert.equal(leafOf("D").file, undefined, "it is no longer a file to reopen");

  // ---- A reopen that ends after its tile went (a workspace switch) says
  // nothing and leaves the layout alone.
  let rejectLate;
  const realApi = sb.api;
  sb.api = () => new Promise((_, rej) => { rejectLate = rej; });
  sb.state.tileRoot = { type: "split", id: "s-W", dir: "horizontal", ratio: 0.5, a: sb.state.tileRoot,
    b: run("createToolTileLeaf")("files", "p1", { id: "W", file: { podId: "p1", path: "/workspace/late.md" } }) };
  reconcile(tileEl("W"), "p1");
  await flush();
  run("disposeFilesTile")("W");
  calls.toast.length = 0;
  calls.persist = 0;
  rejectLate(httpError(404, "404 Not Found"));
  await flush();
  sb.api = realApi;
  assert.deepEqual(calls.toast, [], "no note for a tile no longer shown");
  assert.equal(calls.persist, 0, "the layout is left alone");
  same(leafOf("W").file, { podId: "p1", path: "/workspace/late.md" });

  // ---- A Pod list refresh that shows the image approved (before, or
  // instead of, the approval's pod_vm_status) wakes a reopen parked on the
  // image; one that still shows it quarantined does not, nor does it wake
  // another Pod's or another reason's park. A retry that fails again on the
  // approved Pod backs off: no loop.
  {
    const path = "/workspace/.parkrefresh.md";
    pods[0].vm_status = { image_quarantined: true };
    failing.set(path, [409, "This Pod's custom sandbox image is awaiting admin approval."]);
    sb.state.tileRoot = { type: "split", id: "s-Q", dir: "horizontal", ratio: 0.5, a: sb.state.tileRoot,
      b: run("createToolTileLeaf")("files", "p1", { id: "Q", file: { podId: "p1", path } }) };
    views.length = 0;
    reconcile(tileEl("Q"), "p1");
    await flush();
    const qv = view("Q", "p1");
    assert.equal(qv._previewParked, "image", "refresh: parked on the quarantined image");
    const authPath = "/workspace/.parkrefresh-auth.md";
    failing.set(authPath, [401, "401 Unauthorized"]);
    sb.state.tileRoot = { type: "split", id: "s-QA", dir: "horizontal", ratio: 0.5, a: sb.state.tileRoot,
      b: run("createToolTileLeaf")("files", "p1", { id: "QA", file: { podId: "p1", path: authPath } }) };
    reconcile(tileEl("QA"), "p1");
    await flush();
    assert.equal(view("QA", "p1")._previewParked, "auth");
    const listed = (q) => [{ id: "p1", slug: "web", vm_status: { image_quarantined: q } }, { id: "p2", slug: "infra", vm_status: {} }];
    views.length = 0;
    sb.podList = listed(true);
    await run("refreshPods")();
    await flush();
    assert.deepEqual(views, [], "refresh: still quarantined, no retry");
    assert.equal(qv._previewParked, "image");
    // Approved, but the view request still fails (a 409 of another kind).
    failing.set(path, [409, "409 Conflict: encrypted Pods are unavailable"]);
    sb.podList = listed(false);
    await run("refreshPods")();
    await flush();
    assert.deepEqual(views, ["p1:" + path], "refresh: shown approved, the reopen retries once");
    assert.ok(!qv._previewParked, "refresh: a 409 on an approved Pod does not park again");
    assert.equal(qv._previewRetryDelay, 5000, "refresh: it backs off instead");
    assert.equal(view("QA", "p1")._previewParked, "auth", "refresh: another reason's park is left alone");
    await run("refreshPods")();
    await flush();
    assert.equal(views.length, 1, "refresh: a later refresh does not loop");
    failing.delete(path);
    fireTimer(qv._previewRetryTimer);
    await flush();
    assert.equal(qv.filePath, path, "refresh: reopened once the server answers");
    failing.delete(authPath);
    sb.state.pods = pods;
  }

  // ---- A deleted Pod takes its stored file with it (and drops any tile on the deleted Pod).
  const seen = new Set();
  const pruned = run("pruneTileTree")(sb.state.tileRoot, (l) =>
    run("isToolTileLeaf")(l) ? run("reconcileToolTileLeaf")(l, { podExists: (id) => id === "p1" }, seen) : l
  );
  assert.equal(run("findTileLeafById")(pruned, "G"), null, "G on deleted p2 goes with p2");
  const fAfter = run("findTileLeafById")(pruned, "F");
  assert.ok(fAfter, "F on live p1 stays");
  console.log("ok");
})().catch((e) => { console.error(e); process.exit(1); });
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Files preview VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
