package ui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestHandlerServesAssets(t *testing.T) {
	h := Handler()
	cases := []struct {
		path     string
		wantType string
	}{
		{"/", "text/html"},
		{"/index.html", "text/html"},
		{"/app.js", "javascript"},
		{"/avatar.js", "javascript"},
		{"/ratchet-font.js", "javascript"},
		{"/ratchet-custom.js", "javascript"},
		{"/goldeneye.js", "javascript"},
		{"/goldeneye.html", "text/html"},
		{"/styles.css", "text/css"},
		{"/favicon.svg", "image/svg+xml"},
		{"/favicon.ico", "image/x-icon"},
		{"/apple-touch-icon.png", "image/png"},
		{"/vendor/marked.min.js", "javascript"},
		{"/vendor/mermaid.min.js", "javascript"},
		{"/vendor/xterm.min.js", "javascript"},
		{"/vendor/xterm-addon-fit.min.js", "javascript"},
		{"/vendor/xterm.css", "text/css"},
		{"/vendor/highlight.min.js", "javascript"},
		{"/vendor/highlight-dockerfile.min.js", "javascript"},
		{"/vendor/highlight-nix.min.js", "javascript"},
	}
	for _, c := range cases {
		req := httptest.NewRequest(http.MethodGet, c.path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s: status = %d, want 200", c.path, rec.Code)
			continue
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, c.wantType) {
			t.Errorf("GET %s: Content-Type = %q, want contains %q", c.path, ct, c.wantType)
		}
	}
}

func TestHandlerSPAFallback(t *testing.T) {
	h := Handler()
	req := httptest.NewRequest(http.MethodGet, "/some/deep/client/route", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Errorf("Content-Type = %q, want html", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "<!doctype html>") && !strings.Contains(body, "<html") {
		t.Errorf("SPA fallback did not return index.html")
	}
}

func TestHandlerRejectsAPIPaths(t *testing.T) {
	h := Handler()
	for _, p := range []string{"/api/pods", "/api/me", "/api/events", "/api/webhooks/foo"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s: status = %d, want 404", p, rec.Code)
		}
	}
}

func findNodeBinary() string {
	if p, err := exec.LookPath("node"); err == nil {
		return p
	}
	const fallback = "/opt/mj-harnesses/node/node-v24.22.1-linux-arm64/bin/node"
	if _, err := os.Stat(fallback); err == nil {
		return fallback
	}
	return ""
}

func TestPodPreviewLockTeardownAndSplitMerge(t *testing.T) {
	h := Handler()
	getAsset := func(path string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d", path, rec.Code)
		}
		return rec.Body.String()
	}

	css := getAsset("/styles.css")
	if !strings.Contains(css, ".ws-tool-park[hidden]") {
		t.Error("styles.css missing .ws-tool-park[hidden] off-layout parking rule")
	}
	if !strings.Contains(css, "body.ws-tool-dragging .pod-preview-frame") || !strings.Contains(css, "body.ws-resizing .pod-preview-frame") {
		t.Error("styles.css missing preview iframe pointer-events protection during resizer and tile drags")
	}
	if strings.Contains(css, ".ws-orient-btn") {
		t.Error("styles.css still contains obsolete .ws-orient-btn rules")
	}
	overlayIdx := strings.Index(css, ".pod-preview-overlay {")
	if overlayIdx < 0 {
		t.Fatal("styles.css missing .pod-preview-overlay rule")
	}
	overlayEnd := strings.Index(css[overlayIdx:], "}")
	if overlayEnd < 0 || !strings.Contains(css[overlayIdx:overlayIdx+overlayEnd], "z-index: 3;") {
		t.Errorf(".pod-preview-overlay rule missing z-index: 3:\n%s", css[overlayIdx:overlayIdx+overlayEnd+1])
	}

	appJS := getAsset("/app.js")
	if strings.Contains(appJS, "toggle-workspace-split-orientation") {
		t.Error("app.js still contains obsolete toggle-workspace-split-orientation control")
	}
	// Verify syncWorkspacePane dispatches to BOTH syncPodPreviewPane and
	// syncTerminalPane BEFORE the !isWorkspaceFilesVisible() early return,
	// without returning early after syncPodPreviewPane (so all 3 singleton tiles
	// sync simultaneously when open together).
	syncIdx := strings.Index(appJS, "function syncWorkspacePane()")
	if syncIdx < 0 {
		t.Fatal("app.js missing syncWorkspacePane")
	}
	syncSlice := appJS[syncIdx : syncIdx+600]
	previewSyncPos := strings.Index(syncSlice, "syncPodPreviewPane(pod)")
	termSyncPos := strings.Index(syncSlice, "syncTerminalPane(pod)")
	filesGuardPos := strings.Index(syncSlice, "if (!isWorkspaceFilesVisible()) return;")
	if previewSyncPos < 0 || termSyncPos < 0 || filesGuardPos < 0 || previewSyncPos > termSyncPos || termSyncPos > filesGuardPos {
		t.Fatalf("syncPodPreviewPane and syncTerminalPane must both run before !isWorkspaceFilesVisible() return in syncWorkspacePane:\n%s", syncSlice)
	}
	betweenPreviewAndTerm := syncSlice[previewSyncPos:termSyncPos]
	if strings.Contains(betweenPreviewAndTerm, "return;") {
		t.Fatalf("syncWorkspacePane must not return early after syncPodPreviewPane (breaks multi-tool tiling):\n%s", betweenPreviewAndTerm)
	}

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for Section 9c VM execution test")
	}

	startMarker := "// 9c. Pod Preview"
	endMarker := "function observeTerminalResize(ctrl)"
	sIdx := strings.Index(appJS, startMarker)
	eIdx := strings.Index(appJS, endMarker)
	if sIdx < 0 || eIdx < 0 || eIdx <= sIdx {
		t.Fatalf("could not slice Section 9c from app.js (sIdx=%d, eIdx=%d)", sIdx, eIdx)
	}
	section9c := appJS[sIdx:eIdx]

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

let timers = new Map();
let nextTimer = 1;
let apiCalls = [];
let pendingBookmarksResolve = null;

const frame = {
  _src: "",
  contentWindow: {},
  get src() { return this._src; },
  set src(v) { this._src = v; },
  getAttribute(k) { return k === "src" ? (this._src || null) : null; },
};
const overlay = { innerHTML: "", hidden: true };
const bookmarksBox = {
  innerHTML: "",
  hidden: true,
  querySelector() { return null; },
};
const bodyEl = { dataset: {} };
const form = {
  elements: {
    port: { value: "3000", focus() {} },
    path: { value: "/app" },
  },
};
const host = {
  hidden: false,
  dataset: { podId: "pod-1" },
  innerHTML: "",
  onsubmit: null,
  querySelector(sel) {
    if (sel === "iframe.pod-preview-frame") return frame;
    if (sel === ".pod-preview-overlay") return overlay;
    if (sel === ".pod-preview-bookmarks") return bookmarksBox;
    if (sel === ".pod-preview-body") return bodyEl;
    if (sel === "form.pod-preview-bar") return form;
    return null;
  },
};
const pane = {
  querySelector(sel) {
    if (sel === "#ws-pod-preview-host") return host;
    return null;
  },
};

const podObj = { id: "pod-1", encrypted: true, locked: false };
const sandbox = {
  state: { pods: [podObj] },
  $: (sel) => (sel === "#workspace-pane" ? pane : null),
  esc: (s) => String(s ?? ""),
  escAttr: (s) => String(s ?? ""),
  storageGet: () => null,
  storageSet: () => {},
  isPodLocked: (p) => Boolean(p && p.locked),
  toast: () => {},
  setInterval: (fn) => { const id = nextTimer++; timers.set(id, fn); return id; },
  clearInterval: (id) => { timers.delete(id); },
  fetch: async () => ({ ok: true }),
  api: (url, opts) => {
    apiCalls.push({ url, opts });
    if (url.endsWith("/preview")) {
      return Promise.resolve({ enabled: true, domain: "preview.test", origin_template: "https://{port}-key.preview.test" });
    }
    if (url.endsWith("/preview/sessions")) {
      return Promise.resolve({ origin: "https://3000-key.preview.test", url: "https://3000-key.preview.test/__ratchet_preview/enter?ticket=t1&next=%2Fapp" });
    }
    if (url.endsWith("/preview/bookmarks") && pendingBookmarksResolve === "intercept") {
      return new Promise((resolve) => { pendingBookmarksResolve = resolve; });
    }
    if (url.endsWith("/preview/bookmarks")) {
      return Promise.resolve({ bookmarks: [{ id: "b1", name: "Secret App", port: 3000, path: "/app" }] });
    }
    return Promise.resolve({});
  },
};

vm.createContext(sandbox);
vm.runInContext(process.env.SECTION_9C, sandbox);

(async () => {
  // 1. Prime live preview with open bookmarks and running keepalive.
  vm.runInContext('podPreview.podId = "pod-1";', sandbox);
  await vm.runInContext('loadPodPreview("pod-1", 3000, "/app")', sandbox);
  assert.equal(vm.runInContext("podPreview.status", sandbox), "live");
  assert.ok(frame.src.includes("/__ratchet_preview/enter"), "iframe should hold live preview URL");
  assert.equal(timers.size, 1, "keepalive timer should be active");

  vm.runInContext("togglePodPreviewBookmarks(true)", sandbox);
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(vm.runInContext("podPreview.bookmarksOpen", sandbox), true);
  assert.equal(vm.runInContext("podPreview.bookmarks.length", sandbox), 1);
  assert.equal(bookmarksBox.hidden, false);

  // 2. Start an in-flight bookmark fetch, hide the preview host (as if viewing
  // Files/Terminal/Chat), and lock the Pod.
  pendingBookmarksResolve = "intercept";
  const inflight = vm.runInContext("loadPodPreviewBookmarks()", sandbox);
  host.hidden = true;
  podObj.locked = true;
  const seqBefore = vm.runInContext("podPreview.seq", sandbox);
  vm.runInContext('teardownPodPreviewForLock("pod-1")', sandbox);

  assert.ok(vm.runInContext("podPreview.seq", sandbox) > seqBefore, "seq must increment on lock");
  assert.equal(timers.size, 0, "keepalive timer must stop on lock even when hidden");
  assert.equal(vm.runInContext("podPreview.keepaliveTimer", sandbox), null);
  assert.equal(vm.runInContext("podPreview.bookmarks", sandbox), null, "cached plaintext bookmarks must be wiped");
  assert.equal(vm.runInContext("podPreview.bookmarksOpen", sandbox), false, "bookmark popover must close");
  assert.equal(bookmarksBox.hidden, true);
  assert.equal(bookmarksBox.innerHTML, "");
  assert.equal(frame.src, "about:blank", "iframe must unload decrypted page on lock");
  assert.equal(vm.runInContext("podPreview.status", sandbox), "locked");
  assert.equal(bodyEl.dataset.status, "locked");

  // Resolve the pre-lock in-flight bookmark fetch: stale seq must drop it.
  pendingBookmarksResolve({ bookmarks: [{ id: "b1", name: "Leaked", port: 3000, path: "/" }] });
  pendingBookmarksResolve = null;
  await inflight;
  assert.equal(vm.runInContext("podPreview.bookmarks", sandbox), null, "stale in-flight bookmark response must be ignored");

  // Clicking bookmarks while locked must stay closed.
  vm.runInContext("togglePodPreviewBookmarks(true)", sandbox);
  assert.equal(vm.runInContext("podPreview.bookmarksOpen", sandbox), false);

  // 3. Unlocking and revealing Preview cleanly reloads where the owner left off.
  podObj.locked = false;
  host.hidden = false;
  const sessionsBefore = apiCalls.filter((c) => c.url.endsWith("/preview/sessions")).length;
  vm.runInContext("syncPodPreviewPane(state.pods[0])", sandbox);
  await new Promise((r) => setTimeout(r, 10));
  const sessionsAfter = apiCalls.filter((c) => c.url.endsWith("/preview/sessions")).length;
  assert.equal(sessionsAfter, sessionsBefore + 1, "unlocking must mint a fresh preview session");
  assert.equal(vm.runInContext("podPreview.status", sandbox), "live");
  assert.ok(frame.src.includes("/__ratchet_preview/enter"));

  // 4. Transitioning away from live closes open bookmarks.
  vm.runInContext("togglePodPreviewBookmarks(true)", sandbox);
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(vm.runInContext("podPreview.bookmarksOpen", sandbox), true);
  vm.runInContext('setPodPreviewStatus("asleep")', sandbox);
  assert.equal(vm.runInContext("podPreview.bookmarksOpen", sandbox), false);
  assert.equal(bookmarksBox.hidden, true);
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SECTION_9C="+section9c)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Section 9c VM test failed: %v\n%s", err, string(out))
	}
}

func TestWorkspaceSingletonTilingAndFilesLayout(t *testing.T) {
	h := Handler()
	req := httptest.NewRequest(http.MethodGet, "/app.js", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js: status = %d", rec.Code)
	}
	appJS := rec.Body.String()

	// Verify Files header Upload and Collapse controls are icon-only with title and aria-label.
	for _, action := range []string{`data-action="ws-upload-pick"`, `data-action="ws-collapse-all"`, `data-action="ws-toggle-tree-collapse"`} {
		idx := strings.Index(appJS, action)
		if idx < 0 {
			t.Fatalf("app.js missing %s button", action)
		}
		lineStart := strings.LastIndex(appJS[:idx], "<button")
		lineEnd := strings.Index(appJS[idx:], "</button>")
		if lineStart < 0 || lineEnd < 0 {
			t.Fatalf("could not locate button element around %s", action)
		}
		btnHTML := appJS[lineStart : idx+lineEnd+len("</button>")]
		if !strings.Contains(btnHTML, `title="`) || !strings.Contains(btnHTML, `aria-label="`) {
			t.Errorf("button %s must have title and aria-label:\n%s", action, btnHTML)
		}
		if strings.Contains(btnHTML, "Upload</button>") || strings.Contains(btnHTML, "Collapse</button>") {
			t.Errorf("button %s must be icon-only without visible text label:\n%s", action, btnHTML)
		}
	}

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for Section 1c VM execution test")
	}

	startMarker := "// 1c. Right Sidebar Singleton Tiling"
	endMarker := "function computeChatTilingCollapsed()"
	sIdx := strings.Index(appJS, startMarker)
	eIdx := strings.Index(appJS, endMarker)
	if sIdx < 0 || eIdx < 0 || eIdx <= sIdx {
		t.Fatalf("could not slice Section 1c from app.js (sIdx=%d, eIdx=%d)", sIdx, eIdx)
	}
	section1c := appJS[sIdx:eIdx]

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

const store = new Map();
const pane = { hidden: false, clientWidth: 480 };
const sandbox = {
  WS_TILE_LAYOUT_KEY: "ratchet.wsTileLayout",
  WS_TILE_RATIO_MIN: 0.15,
  WS_TILE_RATIO_MAX: 0.85,
  WS_TILE_WIDE_SPLIT_MIN_PX: 720,
  wsTileNodeSeq: 0,
  state: {
    wsTileRoot: null,
    wsLastFocusedTool: "files",
    podPreviewEnabled: true,
    workspaceSplitPx: null,
  },
  $: (sel) => (sel === "#workspace-pane" ? pane : null),
  storageGet: (k) => (store.has(k) ? store.get(k) : null),
  storageSet: (k, v) => { store.set(k, String(v)); },
  storageRemove: (k) => { store.delete(k); },
  applyWorkspaceLayout: () => {},
  syncWorkspacePane: () => {},
  syncResponsiveChatTiling: () => {},
  selectedBot: () => null,
  updateThreadHead: () => {},
};

vm.createContext(sandbox);
vm.runInContext(process.env.SECTION_1C, sandbox);

// 1. Singleton invariant & unknown tool rejection.
const dirty = vm.runInContext('sanitizeWsTileTree({ type: "split", dir: "horizontal", ratio: 0.99, a: { type: "leaf", tool: "files" }, b: { type: "split", dir: "vertical", ratio: 0.02, a: { type: "leaf", tool: "files" }, b: { type: "leaf", tool: "bogus" } } })', sandbox);
assert.equal(dirty.type, "leaf");
assert.equal(dirty.tool, "files");

// 2. Adaptive click auto-arrangement (narrow vs wide) & close collapsing parent split.
pane.clientWidth = 480;
vm.runInContext('openWsTool("files")', sandbox);
assert.equal(sandbox.state.wsTileRoot.type, "leaf");
vm.runInContext('openWsTool("terminal")', sandbox);
assert.equal(sandbox.state.wsTileRoot.type, "split");
assert.equal(sandbox.state.wsTileRoot.dir, "vertical");
pane.clientWidth = 820;
vm.runInContext('openWsTool("preview")', sandbox);
assert.equal(vm.runInContext('collectWsTileLeaves(state.wsTileRoot).length', sandbox), 3);
assert.equal(sandbox.state.wsTileRoot.b.dir, "horizontal");

// 3. Center drop swaps two open singleton tools; center drop of unopened tool splits adaptively without closing target.
const swapped = vm.runInContext('applyWsTileDrop(state.wsTileRoot, "files", "center", "preview")', sandbox);
assert.equal(swapped.changed, true);
assert.equal(swapped.action, "swap");
assert.deepEqual([...vm.runInContext('collectWsTileLeaves(' + JSON.stringify(swapped.root) + ').map(l => l.tool)', sandbox)], ["preview", "terminal", "files"]);

vm.runInContext('closeWsTool("preview")', sandbox);
assert.equal(vm.runInContext('collectWsTileLeaves(state.wsTileRoot).length', sandbox), 2);
const pillDrop = vm.runInContext('applyWsTileDrop(state.wsTileRoot, "files", "center", "preview")', sandbox);
assert.equal(pillDrop.changed, true);
assert.equal(pillDrop.action, "split");
assert.equal(vm.runInContext('collectWsTileLeaves(' + JSON.stringify(pillDrop.root) + ').length', sandbox), 3);

// 4. Preview gating when podPreviewEnabled is false collapses cleanly without corrupting single-preview saved tree.
sandbox.state.wsTileRoot = { type: "leaf", id: "p1", tool: "preview" };
sandbox.state.podPreviewEnabled = false;
assert.equal(vm.runInContext("effectiveWsTileTree()", sandbox), null);
assert.equal(vm.runInContext('openWsTool("preview").changed', sandbox), false);

// 5. Legacy localStorage migration ("split" + "vertical" -> horizontal a=files,b=terminal).
store.clear();
store.set("ratchet.workspaceView", "split");
store.set("ratchet.workspaceSplitOrientation", "vertical");
store.set("ratchet.workspaceSplitRatio", "0.35");
vm.runInContext("hydrateWsTileLayout()", sandbox);
assert.equal(sandbox.state.wsTileRoot.type, "split");
assert.equal(sandbox.state.wsTileRoot.dir, "horizontal");
assert.equal(sandbox.state.wsTileRoot.ratio, 0.35);
assert.equal(sandbox.state.wsTileRoot.a.tool, "files");
assert.equal(sandbox.state.wsTileRoot.b.tool, "terminal");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SECTION_1C="+section1c)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Section 1c VM test failed: %v\n%s", err, string(out))
	}
}
