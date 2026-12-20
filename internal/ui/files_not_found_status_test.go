package ui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Only a 404 is a deletion in the Files client (backlog #106): the tree's
// hydration, a folder's load, the auto-refresh and the open preview's refresh
// prune a folder or mark the file deleted on the status alone, never because a
// message says "not found". A 5xx whose message says "not found" is an error
// shown in place: nothing is pruned or dropped. Run in a VM with the real
// app.js code.
func TestFilesNotFoundByStatusVM(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/app.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js: status = %d", rec.Code)
	}
	appJS := rec.Body.String()
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the Files not-found VM test")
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
		slice("async function hydrateWorkspaceTree(", "async function toggleWorkspaceFolder("),
		slice("function handlePreviewFileDeletedOnDisk(", "function scheduleWorkspaceAutoRefresh("),
	}, "\n")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const httpError = (status, message) => Object.assign(new Error(message), { status });
// Folder listings that fail: dir -> error; the open file's view: an error or a file.
const dirFails = new Map();
let viewResult = null;
const pruned = [];
const newWs = () => ({
  openDirs: new Set(["/workspace/a"]), dirEntries: new Map(), dirErrors: new Map(), loadingDirs: new Set(),
  _dirReqSeq: new Map(), autoRefreshPaths: new Set(), autoRefreshWildcard: false, autoRefreshTimer: 0,
  hydratingTree: false, hydratedTree: false, locked: false, rootError: "",
});
const pod = { id: "p1" };
const sb = {
  state: { pods: [pod], workspaceByPod: new Map() },
  WORKSPACE_AUTOREFRESH_DEBOUNCE_MS: 300,
  activeWsPathDrag: null, wsTreeDrag: null,
  views: [],
  getWsPodCache: (podId) => sb.state.workspaceByPod.get(podId),
  isPodLocked: () => false,
  isDemoMode: () => false,
  nextWorkspaceDirSeq: (ws, d) => { const n = (ws._dirReqSeq.get(d) || 0) + 1; ws._dirReqSeq.set(d, n); return n; },
  normalizeWorkspaceDirPath: (p) => p,
  fetchWorkspaceDir: (podId, dir) => dirFails.has(dir) ? Promise.reject(dirFails.get(dir)) : Promise.resolve([{ name: "x", path: dir + "/x", is_dir: false }]),
  filterInternalEntries: (e) => e,
  pruneOpenDir: (ws, dir) => { pruned.push(dir); ws.openDirs.delete(dir); ws.dirEntries.delete(dir); },
  persistOpenDirsForPod() {},
  filesViewsOfPod: () => sb.views,
  visibleFilesTileViewsOfPod: () => sb.views,
  isAnyFilesViewVisibleForPod: () => true,
  cancelWorkspaceAutoRefresh() {},
  renderWorkspacePaneIfVisible() {}, renderWorkspaceTreeIfVisible() {}, renderWorkspaceAfterMutation() {},
  renderFilesViewViewerIfVisible() {}, refreshEmbeddedWorkspaceMediaInViewer() {},
  showWorkspaceDirtyDiskNotice() {},
  isWorkspacePreviewDirty: () => false,
  pathsAffectFile: () => true, pathsAffectDirectory: () => true,
  workspaceEntriesSignature: (e) => JSON.stringify(e),
  workspacePreviewUnchanged: () => false,
  parentDir: (p) => p.slice(0, p.lastIndexOf("/")) || "/workspace",
  api: () => (viewResult instanceof Error ? Promise.reject(viewResult) : Promise.resolve(viewResult)),
  closeWorkspaceFile() {}, openWorkspaceTarget() {},
  fastStringHash: () => 0, filesViewHost: () => null, isFilesViewVisible: () => false,
  workspaceImagePreviewURL: () => "", fmtBytes: () => "", wsSignature: () => "",
  setTimeout: () => 0, clearTimeout() {},
};
vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
const run = (src) => vm.runInContext(src, sb);
const notFound5xx = () => httpError(500, "500 Internal Server Error: sandbox: stat /workspace/a: not found");
const notFound404 = () => httpError(404, "404 Not Found");

(async () => {
  for (const [name, go] of [
    ["hydrate", async () => { await run("hydrateWorkspaceTree")("p1", { force: true }); }],
    ["ensure", async () => { await run("ensureWorkspaceDir")("p1", "/workspace/a", { force: true }); }],
    ["auto-refresh", async () => { const ws = sb.state.workspaceByPod.get("p1"); ws.autoRefreshWildcard = true; await run("flushWorkspaceAutoRefresh")("p1"); }],
  ]) {
    // A 5xx saying "not found": shown as the folder's error, nothing pruned.
    let ws = newWs();
    sb.state.workspaceByPod.set("p1", ws);
    const v = { dirPath: "/workspace/a", filePath: "" };
    sb.views = [v];
    pruned.length = 0;
    dirFails.set("/workspace/a", notFound5xx());
    await go();
    assert.deepEqual(pruned, [], name + ": a 5xx saying not found prunes nothing");
    assert.ok(ws.openDirs.has("/workspace/a"), name + ": the folder stays open");
    assert.match(ws.dirErrors.get("/workspace/a") || "", /not found/, name + ": the error is shown");
    assert.equal(v.dirPath, "/workspace/a", name + ": the view keeps its folder");
    // A 404 prunes it.
    ws = newWs();
    sb.state.workspaceByPod.set("p1", ws);
    dirFails.set("/workspace/a", notFound404());
    await go();
    assert.deepEqual(pruned, ["/workspace/a"], name + ": a 404 prunes the folder");
    dirFails.delete("/workspace/a");
  }

  // The open preview's refresh: a 5xx saying "not found" keeps the file; a
  // 404 marks it deleted on disk.
  for (const [err, deleted] of [[notFound5xx(), false], [notFound404(), true]]) {
    const v = { filePath: "/workspace/deep/f.md", file: { path: "/workspace/deep/f.md", content: "x" }, fileLoading: false, fileDeleted: false, fileError: "", dirPath: "", dirEntries: new Map() };
    sb.state.workspaceByPod.set("p1", newWs());
    viewResult = err;
    await run("refreshOpenWorkspacePreview")(pod, v, v.filePath, false, [v.filePath]);
    assert.equal(v.fileDeleted, deleted, err.status + ": deleted on disk is " + deleted);
    assert.equal(Boolean(v.file), !deleted, err.status + ": the file is kept unless deleted");
  }
  console.log("ok");
})().catch((e) => { console.error(e); process.exit(1); });
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Files not-found VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
