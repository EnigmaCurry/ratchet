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
	previewSyncPos := strings.Index(syncSlice, "syncPodPreviewView(sidebarPodPreview(), pod)")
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
  vm.runInContext('sidebarPodPreview().podId = "pod-1";', sandbox);
  await vm.runInContext('loadPodPreview(sidebarPodPreview(), "pod-1", 3000, "/app")', sandbox);
  assert.equal(vm.runInContext("sidebarPodPreview().status", sandbox), "live");
  assert.ok(frame.src.includes("/__ratchet_preview/enter"), "iframe should hold live preview URL");
  assert.equal(timers.size, 1, "keepalive timer should be active");

  vm.runInContext("togglePodPreviewBookmarks(sidebarPodPreview(), true)", sandbox);
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(vm.runInContext("sidebarPodPreview().bookmarksOpen", sandbox), true);
  assert.equal(vm.runInContext("sidebarPodPreview().bookmarks.length", sandbox), 1);
  assert.equal(bookmarksBox.hidden, false);

  // 2. Start an in-flight bookmark fetch, hide the preview host (as if viewing
  // Files/Terminal/Chat), and lock the Pod.
  pendingBookmarksResolve = "intercept";
  const inflight = vm.runInContext("loadPodPreviewBookmarks(sidebarPodPreview())", sandbox);
  host.hidden = true;
  podObj.locked = true;
  const seqBefore = vm.runInContext("sidebarPodPreview().seq", sandbox);
  vm.runInContext('teardownPodPreviewForLock(sidebarPodPreview(), "pod-1")', sandbox);

  assert.ok(vm.runInContext("sidebarPodPreview().seq", sandbox) > seqBefore, "seq must increment on lock");
  assert.equal(timers.size, 0, "keepalive timer must stop on lock even when hidden");
  assert.equal(vm.runInContext("sidebarPodPreview().keepaliveTimer", sandbox), null);
  assert.equal(vm.runInContext("sidebarPodPreview().bookmarks", sandbox), null, "cached plaintext bookmarks must be wiped");
  assert.equal(vm.runInContext("sidebarPodPreview().bookmarksOpen", sandbox), false, "bookmark popover must close");
  assert.equal(bookmarksBox.hidden, true);
  assert.equal(bookmarksBox.innerHTML, "");
  assert.equal(frame.src, "about:blank", "iframe must unload decrypted page on lock");
  assert.equal(vm.runInContext("sidebarPodPreview().status", sandbox), "locked");
  assert.equal(bodyEl.dataset.status, "locked");

  // Resolve the pre-lock in-flight bookmark fetch: stale seq must drop it.
  pendingBookmarksResolve({ bookmarks: [{ id: "b1", name: "Leaked", port: 3000, path: "/" }] });
  pendingBookmarksResolve = null;
  await inflight;
  assert.equal(vm.runInContext("sidebarPodPreview().bookmarks", sandbox), null, "stale in-flight bookmark response must be ignored");

  // Clicking bookmarks while locked must stay closed.
  vm.runInContext("togglePodPreviewBookmarks(sidebarPodPreview(), true)", sandbox);
  assert.equal(vm.runInContext("sidebarPodPreview().bookmarksOpen", sandbox), false);

  // 3. Unlocking and revealing Preview cleanly reloads where the owner left off.
  podObj.locked = false;
  host.hidden = false;
  const sessionsBefore = apiCalls.filter((c) => c.url.endsWith("/preview/sessions")).length;
  vm.runInContext("syncPodPreviewPane(sidebarPodPreview(), state.pods[0])", sandbox);
  await new Promise((r) => setTimeout(r, 10));
  const sessionsAfter = apiCalls.filter((c) => c.url.endsWith("/preview/sessions")).length;
  assert.equal(sessionsAfter, sessionsBefore + 1, "unlocking must mint a fresh preview session");
  assert.equal(vm.runInContext("sidebarPodPreview().status", sandbox), "live");
  assert.ok(frame.src.includes("/__ratchet_preview/enter"));

  // 4. Transitioning away from live closes open bookmarks.
  vm.runInContext("togglePodPreviewBookmarks(sidebarPodPreview(), true)", sandbox);
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(vm.runInContext("sidebarPodPreview().bookmarksOpen", sandbox), true);
  vm.runInContext('setPodPreviewStatus(sidebarPodPreview(), "asleep")', sandbox);
  assert.equal(vm.runInContext("sidebarPodPreview().bookmarksOpen", sandbox), false);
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

// 4. Preview gating when both podPreviewEnabled and podPreviewCdpEnabled are false collapses cleanly without corrupting single-preview saved tree, while CDP-only mode allows Preview without RATCHET_PREVIEW_DOMAIN.
sandbox.state.wsTileRoot = { type: "leaf", id: "p1", tool: "preview" };
sandbox.state.podPreviewEnabled = false;
sandbox.state.podPreviewCdpEnabled = false;
assert.equal(vm.runInContext("isAnyPodPreviewEnabled()", sandbox), false);
assert.equal(vm.runInContext("effectiveWsTileTree()", sandbox), null);
assert.equal(vm.runInContext('openWsTool("preview").changed', sandbox), false);

sandbox.state.podPreviewCdpEnabled = true;
assert.equal(vm.runInContext("isAnyPodPreviewEnabled()", sandbox), true);
assert.equal(vm.runInContext("effectiveWsTileTree().tool", sandbox), "preview");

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

func TestHybridPodPreviewCdpViewportAndShowPreview(t *testing.T) {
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
	for _, want := range []string{
		".pod-preview-stage.is-fixed",
		".pod-preview-device-frame",
		".pod-preview-surface",
		".pod-preview-canvas",
		"body.ws-resizing .pod-preview-canvas",
		"body.ws-tool-dragging .pod-preview-canvas",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("styles.css missing hybrid preview rule %q", want)
		}
	}
	barIdx := strings.Index(css, ".pod-preview-bar {")
	if barIdx < 0 {
		t.Fatal("styles.css missing .pod-preview-bar rule")
	}
	barEnd := strings.Index(css[barIdx:], "}")
	if barEnd < 0 || !strings.Contains(css[barIdx:barIdx+barEnd], "flex-wrap: wrap;") {
		t.Errorf(".pod-preview-bar must include flex-wrap: wrap for narrow tiles:\n%s", css[barIdx:barIdx+barEnd+1])
	}
	if !strings.Contains(css, ".icon-btn:hover:where(:not(:disabled))") {
		t.Errorf("styles.css must scope .icon-btn:hover with :where(:not(:disabled)) to preserve (0,2,0) specificity")
	}
	iconDisIdx := strings.Index(css, ".icon-btn:disabled {")
	if iconDisIdx < 0 {
		t.Fatal("styles.css missing .icon-btn:disabled rule")
	}
	iconDisEnd := strings.Index(css[iconDisIdx:], "}")
	iconDisRule := css[iconDisIdx : iconDisIdx+iconDisEnd+1]
	if !strings.Contains(iconDisRule, "opacity:") || !strings.Contains(iconDisRule, "cursor: not-allowed;") {
		t.Errorf(".icon-btn:disabled must dim and show not-allowed cursor:\n%s", iconDisRule)
	}
	if strings.Contains(iconDisRule, "pointer-events: none") {
		t.Errorf(".icon-btn:disabled must not disable pointer-events so native title tooltips work on hover:\n%s", iconDisRule)
	}

	appJS := getAsset("/app.js")
	for _, want := range []string{
		`data-action="pod-preview-screenshot"`,
		`title="Save device-size screenshot to /workspace/screenshots/"`,
		`aria-label="Take screenshot"`,
		`data-action="pod-preview-set-mode"`,
		`"show_preview"`,
		`handleShowPreviewEvent`,
		`openPodPreviewStepTarget`,
		`podForTileEl(tileEl)`,
	} {
		if !strings.Contains(appJS, want) {
			t.Errorf("app.js missing %q", want)
		}
	}

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for Hybrid Pod Preview VM test")
	}

	s1Start := strings.Index(appJS, "// 1c. Right Sidebar Singleton Tiling")
	s1End := strings.Index(appJS, "function computeChatTilingCollapsed()")
	s9Start := strings.Index(appJS, "// 9c. Pod Preview")
	s9End := strings.Index(appJS, "function observeTerminalResize(ctrl)")
	tsStart := strings.Index(appJS, "function toolIcon(name)")
	tsEnd := strings.Index(appJS, "// Pair assistant tool_calls")
	srStart := strings.Index(appJS, "// ---- Where a bot's show_file / show_preview lands")
	srEnd := strings.Index(appJS, "// ---------------------------------------------------------------------------\n// Workspace drag-out")
	if srStart < 0 || srEnd <= srStart {
		t.Fatalf("failed to slice the show routing (%d..%d)", srStart, srEnd)
	}
	if s1Start < 0 || s1End <= s1Start || s9Start < 0 || s9End <= s9Start || tsStart < 0 || tsEnd <= tsStart {
		t.Fatalf("failed to slice app.js sections (1c=%d..%d, 9c=%d..%d, toolSummary=%d..%d)", s1Start, s1End, s9Start, s9End, tsStart, tsEnd)
	}

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

const store = new Map();
const toasts = [];
const apiCalls = [];
const fetchCalls = [];
const wsInstances = [];
let timers = new Map();
let nextTimer = 1;

function makeClassList() {
  const set = new Set();
  return {
    add(...xs) { xs.forEach((x) => set.add(x)); },
    remove(...xs) { xs.forEach((x) => set.delete(x)); },
    toggle(x, force) {
      const on = force === undefined ? !set.has(x) : Boolean(force);
      if (on) set.add(x); else set.delete(x);
      return on;
    },
    contains(x) { return set.has(x); },
  };
}

const stage = { clientWidth: 600, clientHeight: 500, classList: makeClassList() };
const deviceFrame = { style: {} };
const surface = { style: {} };
const frame = {
  _src: "about:blank",
  hidden: false,
  contentWindow: {},
  get src() { return this._src; },
  set src(v) { this._src = v; },
  getAttribute(k) { return k === "src" ? this._src : null; },
};

let clearCalls = 0;
let drawCalls = 0;
let focusedCanvas = false;
let canvasRect = { left: 20, top: 40, width: 195, height: 422 };
const canvasListeners = new Map();
const canvasCtx = {
  clearRect() { clearCalls++; },
  drawImage() { drawCalls++; },
};
const canvas = {
  width: 1,
  height: 1,
  hidden: true,
  focus() { focusedCanvas = true; },
  getContext(kind) { return kind === "2d" ? canvasCtx : null; },
  getBoundingClientRect() { return canvasRect; },
  addEventListener(type, fn) { canvasListeners.set(type, fn); },
};

const overlay = { innerHTML: "", hidden: true };
const bookmarksBox = { innerHTML: "", hidden: true, querySelector() { return null; } };
const bodyEl = { dataset: {} };
const modeSegBtns = [
  { dataset: { mode: "iframe" }, classList: makeClassList(), setAttribute() {} },
  { dataset: { mode: "cdp" }, classList: makeClassList(), setAttribute() {} },
];
const modeSeg = { hidden: true, querySelectorAll() { return modeSegBtns; } };
const tabBtn = { hidden: false, disabled: false };
const shotBtn = { hidden: true, disabled: true, title: "", innerHTML: "📸", classList: makeClassList() };
const backBtn = { hidden: true, disabled: true };
const fwdBtn = { hidden: true, disabled: true };
const vpToggle = { textContent: "Responsive", classList: makeClassList(), setAttribute() {} };
const fitOpt = { value: "fit", textContent: "Fit" };
const zoomSel = {
  value: "fit",
  querySelector(sel) {
    if (sel === 'option[value="fit"]') return fitOpt;
    if (["0.25","0.5","0.75","1","1.25","1.5"].some((v) => sel === 'option[value="' + v + '"]')) return {};
    return null;
  },
  appendChild() {},
};
const customOpt = { hidden: true, textContent: "" };
const presetSel = {
  value: "responsive",
  querySelector(sel) { return sel === 'option[value="custom"]' ? customOpt : null; },
};
const dimsWrap = { hidden: true };
const zoomWrap = { hidden: true };
const wInput = { value: "1280" };
const hInput = { value: "800" };
const form = {
  elements: {
    port: { value: "3000", focus() {} },
    path: { value: "/app" },
  },
};

const host = {
  hidden: false,
  dataset: {},
  _html: "",
  get innerHTML() { return this._html; },
  set innerHTML(v) {
    this._html = v;
    delete canvas._hasPodPreviewEvents;
  },
  querySelector(sel) {
    switch (sel) {
      case ".pod-preview-body": return bodyEl;
      case ".pod-preview-stage": return stage;
      case ".pod-preview-device-frame": return deviceFrame;
      case ".pod-preview-surface": return surface;
      case "iframe.pod-preview-frame": return frame;
      case "canvas.pod-preview-canvas": return canvas;
      case ".pod-preview-overlay": return overlay;
      case ".pod-preview-bookmarks": return bookmarksBox;
      case "form.pod-preview-bar": return form;
      case ".pod-preview-mode-seg": return modeSeg;
      case '[data-action="pod-preview-open-tab"]': return tabBtn;
      case '[data-action="pod-preview-screenshot"]': return shotBtn;
      case '[data-action="pod-preview-back"]': return backBtn;
      case '[data-action="pod-preview-forward"]': return fwdBtn;
      case '[data-action="pod-preview-toggle-viewport-mode"]': return vpToggle;
      case ".pod-preview-preset-select": return presetSel;
      case ".pod-preview-zoom-select": return zoomSel;
      case ".pod-preview-dims": return dimsWrap;
      case ".pod-preview-zoom": return zoomWrap;
      case 'input[name="vpWidth"]': return wInput;
      case 'input[name="vpHeight"]': return hInput;
      default: return null;
    }
  },
};
const pane = {
  hidden: false,
  clientWidth: 820,
  querySelector(sel) { return sel === "#ws-pod-preview-host" ? host : null; },
};

class MockWebSocket {
  constructor(url) {
    this.url = url;
    this.readyState = 0;
    this.sent = [];
    this.closed = false;
    wsInstances.push(this);
  }
  open() {
    this.readyState = 1;
    if (this.onopen) this.onopen();
  }
  receive(obj) {
    if (this.onmessage) this.onmessage({ data: JSON.stringify(obj) });
  }
  send(data) {
    this.sent.push(JSON.parse(data));
  }
  close(code, reason) {
    this.closed = true;
    this.closeCode = code;
    this.readyState = 3;
    if (this.onclose) this.onclose({ code, reason });
  }
}
MockWebSocket.OPEN = 1;

const pod1 = { id: "pod-1", encrypted: true, locked: false };
const pod2 = { id: "pod-2", encrypted: false, locked: false };

const sandbox = {
  WS_TILE_LAYOUT_KEY: "ratchet.wsTileLayout",
  WS_TILE_RATIO_MIN: 0.15,
  WS_TILE_RATIO_MAX: 0.85,
  WS_TILE_WIDE_SPLIT_MIN_PX: 720,
  wsTileNodeSeq: 0,
  WebSocket: MockWebSocket,
  state: {
    pods: [pod1, pod2],
    selectedBotId: "bot-1",
    wsTileRoot: null,
    wsLastFocusedTool: "files",
    podPreviewEnabled: false,
    podPreviewCdpEnabled: true,
    workspaceSplitPx: null,
  },
  $: (sel) => (sel === "#workspace-pane" ? pane : null),
  esc: (s) => String(s ?? ""),
  escAttr: (s) => String(s ?? ""),
  storageGet: (k) => (store.has(k) ? store.get(k) : null),
  storageSet: (k, v) => { store.set(k, String(v)); },
  storageRemove: (k) => { store.delete(k); },
  isPodLocked: (p) => Boolean(p && p.locked),
  selectedPod: () => pod1,
  selectedBot: () => ({ id: "bot-1", pod_id: "pod-1" }),
  splitShowFilePathTarget: (path, startLine, endLine, anchor) => ({ path, startLine, endLine, anchor }),
  ensureWorkspaceToolOpen: (tool) => sandbox.openWsTool(tool, { skipRender: true }),
  applyWorkspaceLayout: () => {},
  syncWorkspacePane: () => {},
  syncResponsiveChatTiling: () => {},
  updateThreadHead: () => {},
  toast: (msg, kind) => { toasts.push({ msg, kind }); },
  setInterval: (fn) => { const id = nextTimer++; timers.set(id, fn); return id; },
  clearInterval: (id) => { timers.delete(id); },
  setTimeout: (fn) => { const id = nextTimer++; timers.set(id, fn); return id; },
  clearTimeout: (id) => { timers.delete(id); },
  fetch: async (url, opts) => { fetchCalls.push({ url, opts }); return { ok: true }; },
  api: (url, opts) => {
    apiCalls.push({ url, opts });
    if (url.endsWith("/preview")) {
      return Promise.resolve({ enabled: true, domain: "preview.test", origin_template: "https://{port}-key.preview.test" });
    }
    if (url.endsWith("/preview/sessions")) {
      return Promise.resolve({ origin: "https://3000-key.preview.test", url: "https://3000-key.preview.test/__ratchet_preview/enter?ticket=t1&next=%2Fapp" });
    }
    if (url.endsWith("/preview/screenshot")) {
      return Promise.resolve({ path: "/workspace/screenshots/3000-390x844-http.png", width: 390, height: 844, bytes: 12000 });
    }
    if (url.endsWith("/preview/bookmarks")) {
      return Promise.resolve({ bookmarks: [{ id: "bm-1", name: "Mobile Dashboard", port: 3000, path: "/dashboard" }] });
    }
    return Promise.resolve({});
  },
};

vm.createContext(sandbox);
vm.runInContext(process.env.SECTION_1C, sandbox);
vm.runInContext(process.env.SECTION_9C, sandbox);
vm.runInContext(process.env.SECTION_TS, sandbox);
vm.runInContext(process.env.SECTION_SR, sandbox);
// show_preview goes to the Pod's Preview tile: the first opens one, whose
// controller here is the one under test.
vm.runInContext([
  "var previewTileOpens = [], previewTilePods = [], dots = [], podPreviewClaims = new Map();",
  "function podPreviewOwnerView(podId) { return previewTilePods.includes(podId) ? 'tile-pv' : POD_PREVIEW_SIDEBAR_VIEW; }",
  "function placeToolTileBeside(anchorId, kind, podId, opts) { previewTileOpens.push([anchorId, kind, podId, opts.show, opts.focus].join(':')); previewTilePods.push(podId); podPreviewCtrls.set('tile-pv', sidebarPodPreview()); return 'tile-pv'; }",
  "function openPreviewTileForPod(podId) { return placeToolTileBeside('', 'preview', podId, {}); }",
  "function revealToolTile() {}",
  "function findTileLeafById(root, id) { return id === 'tile-pv' && previewTilePods.length ? { id } : null; }",
  "function findTileLeafByBotId(root, botId) { return botId === 'bot-1' ? { id: 'chat-1' } : null; }",
  "function isBotVisibleInTiles(id) { return id === 'bot-1'; }",
  "function getVisibleTileLeaves() { return [{ id: 'chat-1' }, { id: 'tile-pv' }]; }",
  "function setBotToolDot(botId, dot) { dots.push([botId, dot.kind, dot.podId, dot.tileId].join(':')); }",
  "function filesTilesOfPod() { return []; }",
].join("\n"), sandbox);

(async () => {
  // 1. Standalone CDP capability discovery (no preview domain configured).
  vm.runInContext("ensurePodPreviewDOM(sidebarPodPreview(), podPreviewHost(sidebarPodPreview()), state.pods[0])", sandbox);
  assert.equal(vm.runInContext("sidebarPodPreview().mode", sandbox), "cdp", "CDP-only server defaults to cdp mode");
  assert.equal(tabBtn.hidden, true, "standalone tab button hidden without preview domain");
  assert.equal(shotBtn.hidden, false, "screenshot button visible when CDP enabled");
  assert.equal(shotBtn.disabled, false, "screenshot button enabled in CDP mode with valid port");
  assert.equal(shotBtn.title, "Save device-size screenshot to /workspace/screenshots/", "CDP mode screenshot tooltip");
  assert.equal(modeSeg.hidden, true, "mode switcher hidden when only one mode enabled");

  // 2. Hybrid capability discovery (both enabled -> default iframe + visible mode switcher).
  sandbox.state.podPreviewEnabled = true;
  vm.runInContext("syncPodPreviewCapabilitiesUI(sidebarPodPreview())", sandbox);
  assert.equal(vm.runInContext("sidebarPodPreview().mode", sandbox), "iframe", "hybrid server defaults to iframe before explicit switch");
  assert.equal(modeSeg.hidden, false, "mode switcher visible when both modes enabled");
  assert.equal(tabBtn.hidden, false);
  assert.equal(shotBtn.hidden, false, "screenshot button stays visible in Native iframe mode when CDP is allowed");
  assert.equal(shotBtn.disabled, true, "screenshot button disabled in Native iframe mode");
  assert.equal(shotBtn.title, "Screenshots require Live Chrome mode", "Native iframe mode screenshot tooltip");

  // 3. Presets, custom W×H clamping, rotate, Fit auto-zoom, manual zoom, and screenshot gating in iframe mode.
  vm.runInContext('setPodPreviewPreset(sidebarPodPreview(), "mobile")', sandbox);
  assert.equal(vm.runInContext("sidebarPodPreview().viewportMode", sandbox), "fixed");
  assert.equal(vm.runInContext("sidebarPodPreview().width", sandbox), 390);
  assert.equal(vm.runInContext("sidebarPodPreview().height", sandbox), 844);
  assert.equal(vm.runInContext("sidebarPodPreview().zoom", sandbox), "fit");
  // stage 600x500 vs 390x844 -> min(600/390, 500/844, 1) = 500/844 ≈ 0.5924
  assert.equal(vm.runInContext("sidebarPodPreview().effectiveScale", sandbox), 0.5924);
  assert.equal(surface.style.width, "390px");
  assert.equal(surface.style.height, "844px");
  assert.equal(surface.style.transform, "scale(0.5924)");

  // Manual zoom 50% in Native iframe mode -> screenshot button stays disabled and capturePodPreviewScreenshot() is a no-op!
  vm.runInContext('setPodPreviewZoom(sidebarPodPreview(), "50%")', sandbox);
  assert.equal(vm.runInContext("sidebarPodPreview().effectiveScale", sandbox), 0.5);
  await vm.runInContext('loadPodPreview(sidebarPodPreview(), "pod-1", 3000, "/app")', sandbox);
  assert.equal(timers.size, 1, "iframe keepalive active");
  assert.equal(shotBtn.hidden, false, "screenshot button visible in iframe mode with valid loaded port");
  assert.equal(shotBtn.disabled, true, "screenshot button disabled in iframe mode even with valid loaded port");
  assert.equal(shotBtn.title, "Screenshots require Live Chrome mode");
  const apiCountBeforeIframeShot = apiCalls.length;
  const fetchCountBeforeIframeShot = fetchCalls.length;
  await vm.runInContext("capturePodPreviewScreenshot(sidebarPodPreview())", sandbox);
  assert.equal(apiCalls.length, apiCountBeforeIframeShot, "iframe mode capturePodPreviewScreenshot must make zero api calls");
  assert.equal(fetchCalls.length, fetchCountBeforeIframeShot, "iframe mode capturePodPreviewScreenshot must make zero fetch calls");
  assert.equal(vm.runInContext("sidebarPodPreview().screenshotBusy", sandbox), false, "iframe mode capturePodPreviewScreenshot must not set screenshotBusy");

  // Rotate & custom dimension clamping (200..3840).
  vm.runInContext("rotatePodPreviewViewport(sidebarPodPreview())", sandbox);
  assert.equal(vm.runInContext("sidebarPodPreview().width", sandbox), 844);
  assert.equal(vm.runInContext("sidebarPodPreview().height", sandbox), 390);
  vm.runInContext("setPodPreviewDimensions(sidebarPodPreview(), 80, 9000)", sandbox);
  assert.equal(vm.runInContext("sidebarPodPreview().width", sandbox), 200);
  assert.equal(vm.runInContext("sidebarPodPreview().height", sandbox), 3840);
  vm.runInContext('setPodPreviewPreset(sidebarPodPreview(), "mobile")', sandbox);
  vm.runInContext('setPodPreviewZoom(sidebarPodPreview(), "50%")', sandbox);

  // 4. Switch from iframe -> cdp: blanks iframe, stops keepalive, connects WS, enables screenshot button, preserves port/path/viewport/zoom.
  vm.runInContext('setPodPreviewMode(sidebarPodPreview(), "cdp")', sandbox);
  assert.equal(frame.src, "about:blank", "switching to cdp blanks iframe");
  assert.equal(timers.size, 0, "switching to cdp stops iframe keepalive");
  assert.equal(shotBtn.hidden, false, "screenshot button visible in CDP mode");
  assert.equal(shotBtn.disabled, false, "switching to cdp enables screenshot button");
  assert.equal(shotBtn.title, "Save device-size screenshot to /workspace/screenshots/", "switching to cdp restores screenshot tooltip");
  assert.equal(wsInstances.length, 1);
  const ws = wsInstances[0];
  assert.ok(ws.url.includes("/api/pods/pod-1/preview/cdp?port=3000&path=%2Fapp"));

  // In CDP mode before WS is open, HTTP fallback screenshot still sends exact zoom-independent 390x844 even at 50% zoom!
  await vm.runInContext("capturePodPreviewScreenshot(sidebarPodPreview())", sandbox);
  const httpShot = apiCalls.find((c) => c.url.endsWith("/preview/screenshot"));
  assert.ok(httpShot, "CDP mode screenshot before WS open calls HTTP endpoint");
  assert.equal(httpShot.opts.body.width, 390);
  assert.equal(httpShot.opts.body.height, 844);
  assert.ok(toasts.some((t) => t.msg.includes("3000-390x844-http.png (390x844)")));

  ws.open();
  assert.equal(ws.sent[0].type, "viewport");
  assert.equal(ws.sent[0].width, 390);
  assert.equal(ws.sent[0].height, 844);
  assert.equal(ws.sent[0].mobile, true);

  // Changing UI zoom MUST NOT resend CDP viewport!
  const sentBeforeZoom = ws.sent.length;
  vm.runInContext("stepPodPreviewZoom(sidebarPodPreview(), 1)", sandbox);
  assert.equal(ws.sent.length, sentBeforeZoom, "UI zoom change must not resend CDP viewport");

  // Receive status, frame, pointer click (at 50% visual rect 195x422 -> maps to exact 390x844 center 195,422), key, history, screenshot.
  ws.receive({ type: "status", status: "live", port: 3000, path: "/app" });
  ws.receive({ type: "frame", data: "ZmFrZWpwZWc=", width: 390, height: 844, session_id: 1 });
  assert.equal(canvas.width, 390);
  assert.equal(canvas.height, 844);
  assert.equal(drawCalls, 1);

  canvasRect = { left: 20, top: 40, width: 195, height: 422 };
  canvasListeners.get("pointerdown")({ clientX: 20 + 97.5, clientY: 40 + 211, button: 0, buttons: 1, detail: 1, shiftKey: true });
  assert.equal(focusedCanvas, true, "pointerdown focuses canvas");
  const mouseMsg = ws.sent[ws.sent.length - 1];
  assert.equal(mouseMsg.type, "mouse");
  assert.equal(mouseMsg.event, "mousePressed");
  assert.equal(mouseMsg.x, 195);
  assert.equal(mouseMsg.y, 422);
  assert.equal(mouseMsg.modifiers, 8);

  let keyPrevented = false;
  canvasListeners.get("keydown")({ key: "Enter", code: "Enter", ctrlKey: false, altKey: true, preventDefault() { keyPrevented = true; }, stopPropagation() {} });
  assert.equal(keyPrevented, true);
  const keyMsg = ws.sent[ws.sent.length - 1];
  assert.equal(keyMsg.type, "key");
  assert.equal(keyMsg.event, "keyDown");
  assert.equal(keyMsg.text, "\r");
  assert.equal(keyMsg.windowsVirtualKeyCode, 13);
  assert.equal(keyMsg.modifiers, 1);

  vm.runInContext("podPreviewHistoryBack(sidebarPodPreview())", sandbox);
  assert.equal(ws.sent[ws.sent.length - 1].type, "back");
  vm.runInContext("podPreviewHistoryForward(sidebarPodPreview())", sandbox);
  assert.equal(ws.sent[ws.sent.length - 1].type, "forward");
  vm.runInContext("reloadPodPreview(sidebarPodPreview())", sandbox);
  assert.equal(ws.sent[ws.sent.length - 1].type, "reload");

  await vm.runInContext("capturePodPreviewScreenshot(sidebarPodPreview())", sandbox);
  assert.equal(ws.sent[ws.sent.length - 1].type, "screenshot");
  ws.receive({ type: "screenshot_saved", path: "/workspace/screenshots/3000-390x844-live.png", width: 390, height: 844, bytes: 9999 });
  assert.ok(toasts.some((t) => t.msg === "Saved screenshot: 3000-390x844-live.png (390x844)"));

  // 5. show_preview SSE opens Preview alongside open Files + Terminal without closing them, and ignores background Pods.
  vm.runInContext('closeWsTool("preview", { skipRender: true })', sandbox);
  vm.runInContext('openWsTool("files", { skipRender: true })', sandbox);
  vm.runInContext('openWsTool("terminal", { skipRender: true })', sandbox);
  assert.deepEqual([...vm.runInContext('collectWsTileLeaves(state.wsTileRoot).map((l) => l.tool)', sandbox)], ["files", "terminal"]);

  // Unrelated pod-2 event ignored:
  vm.runInContext('handleShowPreviewEvent({ type: "show_preview", pod_id: "pod-2", bot_id: "bot-2", payload: { pod_id: "pod-2", port: 9999, path: "/hijack", mode: "cdp" } })', sandbox);
  assert.equal(vm.runInContext("previewTileOpens.length", sandbox), 0, "a pod-2 show_preview by a bot not on screen must not open a tile");
  assert.deepEqual([...vm.runInContext("dots", sandbox)], ["bot-2:preview:pod-2:"], "it leaves a dot on bot-2");
  assert.equal(store.get("ratchet.podPreview.pod-2"), JSON.stringify({ port: 9999, path: "/hijack" }), "pod-2 remembers the port");
  assert.equal(vm.runInContext("sidebarPodPreview().port", sandbox), 3000);

  // Active pod-1 show_preview event opens a Preview tile, applies tablet preset, and NEVER sends duplicate {type:"navigate"} over open WS:
  ws.sent.length = 0;
  vm.runInContext('sidebarPodPreview().bookmarks = [];', sandbox);
  vm.runInContext('handleShowPreviewEvent({ type: "show_preview", pod_id: "pod-1", bot_id: "bot-1", payload: { pod_id: "pod-1", bot_id: "bot-1", port: 5173, path: "/dashboard", mode: "cdp", viewport_mode: "fixed", width: 768, height: 1024, preset: "tablet", zoom: "fit", bookmark_name: "Tablet Dash", screenshot_path: "/workspace/screenshots/5173-768x1024.png" } })', sandbox);
  await new Promise((r) => setTimeout(r, 10));
  assert.deepEqual([...vm.runInContext("previewTileOpens", sandbox)], ["chat-1:preview:pod-1:false:false"], "show_preview adds a Preview tile beside bot-1's chat, without focus or a narrow switch");
  assert.equal(ws.sent.filter((m) => m.type === "navigate").length, 0, "attachExisting show_preview must never send duplicate navigate");
  assert.equal(vm.runInContext("sidebarPodPreview().preset", sandbox), "tablet");
  assert.equal(vm.runInContext("sidebarPodPreview().width", sandbox), 768);
  assert.equal(vm.runInContext("sidebarPodPreview().height", sandbox), 1024);
  assert.equal(vm.runInContext("sidebarPodPreview().bookmarks.length", sandbox), 1, "bookmark_name triggers bookmark refresh");
  assert.ok(toasts.some((t) => t.msg.includes("5173-768x1024.png")));

  // Custom dimensions set mobile=false (only mobile/tablet presets set mobile=true):
  vm.runInContext("setPodPreviewDimensions(sidebarPodPreview(), 412, 732)", sandbox);
  assert.equal(ws.sent[ws.sent.length - 1].mobile, false, "custom W×H must set mobile=false");

  // Historical step replay (openPodPreviewStepTarget) actively navigates (attachExisting=false):
  ws.sent.length = 0;
  vm.runInContext('openPodPreviewStepTarget(state.pods[0], { port: 8080, path: "/replay", mode: "cdp", preset: "mobile" })', sandbox);
  assert.equal(ws.sent.filter((m) => m.type === "navigate" && m.port === 8080 && m.path === "/replay").length, 1);

  // Unsubmitted toolbar port falls back to HTTP screenshot instead of zero-arg WS screenshot:
  ws.receive({ type: "status", status: "live", port: 8080, path: "/replay" });
  form.elements.port.value = "9090";
  form.elements.path.value = "/other";
  ws.sent.length = 0;
  const httpShotsBefore = apiCalls.filter((c) => c.url.endsWith("/preview/screenshot")).length;
  await vm.runInContext("capturePodPreviewScreenshot(sidebarPodPreview())", sandbox);
  assert.equal(ws.sent.filter((m) => m.type === "screenshot").length, 0);
  assert.equal(apiCalls.filter((c) => c.url.endsWith("/preview/screenshot")).length, httpShotsBefore + 1);

  // Sleeping Pod receiving status:"stopped" shows "asleep" and does not reconnect-loop on syncPodPreviewPane:
  pod1.vm_status = { state: "reaped" };
  ws.receive({ type: "status", status: "stopped", error: "" });
  assert.equal(vm.runInContext("sidebarPodPreview().status", sandbox), "asleep");

  // toolSummary formatting for show_preview:
  const sum = vm.runInContext('toolSummary("show_preview", JSON.stringify({ port: 5173, path: "/dashboard", viewport: "mobile", screenshot: "true" }))', sandbox);
  assert.equal(sum, "show_preview — :5173/dashboard (mobile) 📸");

  // 6. teardownPodPreviewForLock while parked in #ws-tool-park[hidden] closes CDP WS, wipes canvas to 1×1, blanks iframe, clears bookmarks.
  host.hidden = true;
  pod1.locked = true;
  const clearsBefore = clearCalls;
  vm.runInContext('teardownPodPreviewForLock(sidebarPodPreview(), "pod-1")', sandbox);
  assert.equal(ws.closed, true, "CDP WS must close on lock");
  assert.equal(vm.runInContext("sidebarPodPreview().cdpWs", sandbox), null);
  assert.ok(clearCalls > clearsBefore, "canvas clearRect must run on lock");
  assert.equal(canvas.width, 1, "canvas width reset to 1 so zero decrypted pixels remain");
  assert.equal(canvas.height, 1, "canvas height reset to 1 so zero decrypted pixels remain");
  assert.equal(frame.src, "about:blank");
  assert.equal(vm.runInContext("sidebarPodPreview().bookmarks", sandbox), null);
  assert.equal(vm.runInContext("sidebarPodPreview().status", sandbox), "locked");
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(
		os.Environ(),
		"SECTION_1C="+appJS[s1Start:s1End],
		"SECTION_9C="+appJS[s9Start:s9End],
		"SECTION_TS="+appJS[tsStart:tsEnd],
		"SECTION_SR="+appJS[srStart:srEnd],
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Hybrid Pod Preview VM test failed: %v\n%s", err, string(out))
	}
}

func TestPodPreviewCdpHiDPICanvasAndResponsiveDpr(t *testing.T) {
	h := Handler()
	req := httptest.NewRequest(http.MethodGet, "/app.js", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js: status = %d", rec.Code)
	}
	appJS := rec.Body.String()

	if !strings.Contains(appJS, "function podPreviewClientDpr()") {
		t.Fatal("app.js missing podPreviewClientDpr()")
	}

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for HiDPI Pod Preview VM test")
	}

	s9Start := strings.Index(appJS, "// 9c. Pod Preview")
	s9End := strings.Index(appJS, "function observeTerminalResize(ctrl)")
	if s9Start < 0 || s9End <= s9Start {
		t.Fatalf("failed to slice Section 9c from app.js (%d..%d)", s9Start, s9End)
	}

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

const store = new Map();
const wsInstances = [];
const timeouts = new Map();
let nextTimer = 1;
let resizeObserverCb = null;
const windowListeners = new Map();

function makeClassList() {
  const set = new Set();
  return {
    add(...xs) { xs.forEach((x) => set.add(x)); },
    remove(...xs) { xs.forEach((x) => set.delete(x)); },
    toggle(x, force) {
      const on = force === undefined ? !set.has(x) : Boolean(force);
      if (on) set.add(x); else set.delete(x);
      return on;
    },
    contains(x) { return set.has(x); },
  };
}

const stage = { clientWidth: 800, clientHeight: 600, classList: makeClassList() };
const deviceFrame = { style: {} };
const surface = { style: {} };
const frame = {
  _src: "about:blank",
  hidden: true,
  contentWindow: {},
  get src() { return this._src; },
  set src(v) { this._src = v; },
  getAttribute(k) { return k === "src" ? this._src : null; },
};

const drawLog = [];
let canvasRect = { left: 10, top: 20, width: 800, height: 600 };
const canvasListeners = new Map();
const canvasCtx = {
  clearRect() {},
  drawImage(src, x, y, w, h) {
    drawLog.push({ src, x, y, w, h });
  },
};
const canvas = {
  width: 1,
  height: 1,
  style: {},
  hidden: false,
  focus() {},
  getContext(kind) { return kind === "2d" ? canvasCtx : null; },
  getBoundingClientRect() { return canvasRect; },
  addEventListener(type, fn) { canvasListeners.set(type, fn); },
};

const overlay = { innerHTML: "", hidden: true };
const bookmarksBox = { innerHTML: "", hidden: true, querySelector() { return null; } };
const bodyEl = { dataset: {} };
const fitOpt = { value: "fit", textContent: "Fit" };
const zoomSel = {
  value: "fit",
  querySelector(sel) {
    if (sel === 'option[value="fit"]') return fitOpt;
    if (["0.25","0.5","0.75","1","1.25","1.5"].some((v) => sel === 'option[value="' + v + '"]')) return {};
    return null;
  },
  appendChild() {},
};
const customOpt = { hidden: true, textContent: "" };
const presetSel = {
  value: "responsive",
  querySelector(sel) { return sel === 'option[value="custom"]' ? customOpt : null; },
};
const form = {
  elements: {
    port: { value: "3000", focus() {} },
    path: { value: "/webgl" },
  },
};

const host = {
  hidden: false,
  dataset: {},
  _html: "",
  get innerHTML() { return this._html; },
  set innerHTML(v) {
    this._html = v;
    delete canvas._hasPodPreviewEvents;
  },
  querySelector(sel) {
    switch (sel) {
      case ".pod-preview-body": return bodyEl;
      case ".pod-preview-stage": return stage;
      case ".pod-preview-device-frame": return deviceFrame;
      case ".pod-preview-surface": return surface;
      case "iframe.pod-preview-frame": return frame;
      case "canvas.pod-preview-canvas": return canvas;
      case ".pod-preview-overlay": return overlay;
      case ".pod-preview-bookmarks": return bookmarksBox;
      case "form.pod-preview-bar": return form;
      case ".pod-preview-preset-select": return presetSel;
      case ".pod-preview-zoom-select": return zoomSel;
      default: return null;
    }
  },
};
const pane = {
  hidden: false,
  querySelector(sel) { return sel === "#ws-pod-preview-host" ? host : null; },
};

class MockWebSocket {
  constructor(url) {
    this.url = url;
    this.readyState = 0;
    this.sent = [];
    wsInstances.push(this);
  }
  open() {
    this.readyState = 1;
    if (this.onopen) this.onopen();
  }
  receive(obj) {
    if (this.onmessage) this.onmessage({ data: JSON.stringify(obj) });
  }
  send(data) {
    this.sent.push(JSON.parse(data));
  }
  close() {
    this.readyState = 3;
  }
}
MockWebSocket.OPEN = 1;

let nextDecodedNaturalW = 1600;
let nextDecodedNaturalH = 1200;
class MockImage {
  constructor() {
    this.naturalWidth = 0;
    this.naturalHeight = 0;
    this.onload = null;
    this.onerror = null;
  }
  set src(v) {
    this._src = v;
    this.naturalWidth = nextDecodedNaturalW;
    this.naturalHeight = nextDecodedNaturalH;
    if (this.onload) this.onload();
  }
  get src() {
    return this._src;
  }
}

class MockResizeObserver {
  constructor(cb) {
    resizeObserverCb = cb;
  }
  observe() {}
  disconnect() {}
}

function flushTimeouts() {
  const pending = [...timeouts.entries()];
  timeouts.clear();
  for (const [, fn] of pending) {
    fn();
  }
}

const win = {
  devicePixelRatio: 1.5,
  location: { protocol: "https:", host: "ratchet.test" },
  addEventListener(type, fn) {
    windowListeners.set(type, fn);
  },
};

const pod1 = { id: "pod-1", encrypted: false, locked: false };
const sandbox = {
  window: win,
  WebSocket: MockWebSocket,
  Image: MockImage,
  ResizeObserver: MockResizeObserver,
  state: {
    pods: [pod1],
    selectedBotId: "bot-1",
    podPreviewEnabled: false,
    podPreviewCdpEnabled: true,
  },
  $: (sel) => (sel === "#workspace-pane" ? pane : null),
  esc: (s) => String(s ?? ""),
  escAttr: (s) => String(s ?? ""),
  storageGet: (k) => (store.has(k) ? store.get(k) : null),
  storageSet: (k, v) => { store.set(k, String(v)); },
  isPodLocked: () => false,
  toast: () => {},
  setInterval: () => nextTimer++,
  clearInterval: () => {},
  setTimeout: (fn) => { const id = nextTimer++; timeouts.set(id, fn); return id; },
  clearTimeout: (id) => { timeouts.delete(id); },
  api: () => Promise.resolve({}),
};

vm.createContext(sandbox);
vm.runInContext(process.env.SECTION_9C, sandbox);

(async () => {
  // 1. Verify podPreviewClientDpr() clamping [1, 2] & clean 2-decimal rounding.
  win.devicePixelRatio = 1;
  assert.equal(vm.runInContext("podPreviewClientDpr()", sandbox), 1);
  win.devicePixelRatio = 0.5;
  assert.equal(vm.runInContext("podPreviewClientDpr()", sandbox), 1, "sub-1x DPR clamps up to 1");
  win.devicePixelRatio = 1.25000000004;
  assert.equal(vm.runInContext("podPreviewClientDpr()", sandbox), 1.25);
  win.devicePixelRatio = 1.5;
  assert.equal(vm.runInContext("podPreviewClientDpr()", sandbox), 1.5);
  win.devicePixelRatio = 3;
  assert.equal(vm.runInContext("podPreviewClientDpr()", sandbox), 2, "3x DPR clamps to 2x cap");

  // 2. Responsive mode initial WS connect & resize forward window.devicePixelRatio.
  win.devicePixelRatio = 1.5;
  stage.clientWidth = 800;
  stage.clientHeight = 600;
  vm.runInContext("ensurePodPreviewDOM(sidebarPodPreview(), podPreviewHost(sidebarPodPreview()), state.pods[0])", sandbox);
  assert.equal(vm.runInContext("sidebarPodPreview().viewportMode", sandbox), "responsive");

  await vm.runInContext('loadPodPreview(sidebarPodPreview(), "pod-1", 3000, "/webgl")', sandbox);
  assert.equal(wsInstances.length, 1);
  const ws = wsInstances[0];
  const connectURL = new URL(ws.url);
  assert.equal(connectURL.searchParams.get("port"), "3000");
  assert.equal(connectURL.searchParams.get("path"), "/webgl");
  assert.equal(connectURL.searchParams.get("mode"), "responsive");
  assert.equal(connectURL.searchParams.get("width"), "800");
  assert.equal(connectURL.searchParams.get("height"), "600");
  assert.equal(connectURL.searchParams.get("dpr"), "1.5", "initial WS query params must forward responsive DPR 1.5");
  assert.equal(connectURL.searchParams.get("mobile"), "0", "initial WS query params must explicitly include mobile=0");

  ws.open();
  assert.equal(ws.sent.length, 1);
  assert.deepEqual(ws.sent[0], {
    type: "viewport",
    mode: "responsive",
    width: 800,
    height: 600,
    dpr: 1.5,
    mobile: false,
  });

  // Resize stage to 960x720 on a 3x display -> clamps DPR to 2 and forwards on resize.
  win.devicePixelRatio = 3;
  stage.clientWidth = 960;
  stage.clientHeight = 720;
  assert.ok(typeof resizeObserverCb === "function", "ResizeObserver registered on stage");
  resizeObserverCb();
  flushTimeouts();
  assert.deepEqual(ws.sent[ws.sent.length - 1], {
    type: "viewport",
    mode: "responsive",
    width: 960,
    height: 720,
    dpr: 2,
    mobile: false,
  });

  // Move window to a 1x monitor without changing CSS stage size -> window resize forwards dpr=1.
  win.devicePixelRatio = 1;
  assert.ok(windowListeners.has("resize"), "window resize listener registered for monitor DPR changes");
  windowListeners.get("resize")();
  flushTimeouts();
  assert.deepEqual(ws.sent[ws.sent.length - 1], {
    type: "viewport",
    mode: "responsive",
    width: 960,
    height: 720,
    dpr: 1,
    mobile: false,
  });

  // Resize stage to 800x600 on a 2x Retina display.
  win.devicePixelRatio = 2;
  stage.clientWidth = 800;
  stage.clientHeight = 600;
  resizeObserverCb();
  flushTimeouts();
  assert.deepEqual(ws.sent[ws.sent.length - 1], {
    type: "viewport",
    mode: "responsive",
    width: 800,
    height: 600,
    dpr: 2,
    mobile: false,
  });

  ws.receive({
    type: "status",
    status: "live",
    port: 3000,
    path: "/webgl",
    viewport: { mode: "responsive", width: 800, height: 600, dpr: 2, mobile: false },
  });

  // 3. Paint a 1600x1200 HiDPI decoded image for an 800x600 CSS viewport in Responsive mode.
  nextDecodedNaturalW = 1600;
  nextDecodedNaturalH = 1200;
  ws.receive({ type: "frame", data: "aGlkcGktanBlZw==", width: 800, height: 600, dpr: 2, session_id: 10 });
  assert.equal(canvas.width, 1600, "canvas backing width must equal physical 1600px");
  assert.equal(canvas.height, 1200, "canvas backing height must equal physical 1200px");
  assert.equal(drawLog.length, 1);
  assert.equal(drawLog[0].x, 0);
  assert.equal(drawLog[0].y, 0);
  assert.equal(drawLog[0].w, 1600, "drawImage must paint full 1600px width without downscaling");
  assert.equal(drawLog[0].h, 1200, "drawImage must paint full 1200px height without downscaling");
  assert.equal(vm.runInContext("sidebarPodPreview().cdpFrameCssW", sandbox), 800);
  assert.equal(vm.runInContext("sidebarPodPreview().cdpFrameCssH", sandbox), 600);
  assert.equal(surface.style.width, "", "responsive CSS layout must not be inflated by 2x physical canvas.width");
  assert.equal(surface.style.height, "", "responsive CSS layout must not be inflated by 2x physical canvas.height");

  // Pointer click & wheel on 800x600 CSS canvas must map to 800x600 CSS coords (NEVER 1600x1200!).
  canvasRect = { left: 10, top: 20, width: 800, height: 600 };
  canvasListeners.get("pointerdown")({ clientX: 10 + 400, clientY: 20 + 300, button: 0, buttons: 1, detail: 1 });
  const respClick = ws.sent[ws.sent.length - 1];
  assert.equal(respClick.type, "mouse");
  assert.equal(respClick.event, "mousePressed");
  assert.equal(respClick.x, 400, "center click must map to CSS x=400, not physical 800");
  assert.equal(respClick.y, 300, "center click must map to CSS y=300, not physical 600");

  canvasListeners.get("pointerup")({ clientX: 10 + 800, clientY: 20 + 600, button: 0, buttons: 0, detail: 1 });
  const respCorner = ws.sent[ws.sent.length - 1];
  assert.equal(respCorner.x, 800, "bottom-right click must clamp/map to CSS x=800, not 1600");
  assert.equal(respCorner.y, 600, "bottom-right click must clamp/map to CSS y=600, not 1200");

  canvasListeners.get("wheel")({ clientX: 10 + 200, clientY: 20 + 150, deltaX: 0, deltaY: 120, deltaMode: 0, buttons: 0, preventDefault() {} });
  const respWheel = ws.sent[ws.sent.length - 1];
  assert.equal(respWheel.event, "mouseWheel");
  assert.equal(respWheel.x, 200, "wheel event x must map to CSS x=200, not 400");
  assert.equal(respWheel.y, 150, "wheel event y must map to CSS y=150, not 300");

  // 4. Fixed mode (800x600) inside a 400x360 stage with Fit zoom + 1600x1200 HiDPI bitmap:
  // Fit zoom, CSS display dimensions, and pointer coordinates MUST all stay anchored to 800x600 CSS!
  stage.clientWidth = 400;
  stage.clientHeight = 360;
  vm.runInContext("setPodPreviewDimensions(sidebarPodPreview(), 800, 600)", sandbox);
  assert.equal(vm.runInContext("sidebarPodPreview().viewportMode", sandbox), "fixed");
  assert.equal(vm.runInContext("sidebarPodPreview().zoom", sandbox), "fit");
  const fixedVpMsg = ws.sent[ws.sent.length - 1];
  assert.equal(fixedVpMsg.type, "viewport");
  assert.equal(fixedVpMsg.mode, "fixed");
  assert.equal(fixedVpMsg.width, 800);
  assert.equal(fixedVpMsg.height, 600);
  assert.equal(fixedVpMsg.dpr, 1, "Fixed mode preserves 1x preset DPR for exact WxH screenshots");

  // Paint a 1600x1200 HiDPI frame while in Fixed 800x600 Fit-zoom mode and re-run stage layout.
  ws.receive({ type: "frame", data: "aGlkcGktZml4ZWQ=", width: 800, height: 600, dpr: 2, session_id: 11 });
  vm.runInContext("applyPodPreviewStageLayout(sidebarPodPreview())", sandbox);
  assert.equal(canvas.width, 1600);
  assert.equal(canvas.height, 1200);
  assert.equal(drawLog[drawLog.length - 1].w, 1600);
  assert.equal(drawLog[drawLog.length - 1].h, 1200);
  assert.equal(vm.runInContext("sidebarPodPreview().effectiveScale", sandbox), 0.5, "Fit scale must be 400/800=0.5, not 400/1600=0.25");
  assert.equal(surface.style.width, "800px");
  assert.equal(surface.style.height, "600px");
  assert.equal(surface.style.transform, "scale(0.5)");
  assert.equal(deviceFrame.style.width, "400px");
  assert.equal(deviceFrame.style.height, "300px");

  // Click at center of the 50% Fit-zoomed 400x300 visual rect -> maps to (400, 300) in 800x600 CSS space!
  canvasRect = { left: 30, top: 50, width: 400, height: 300 };
  canvasListeners.get("pointerdown")({ clientX: 30 + 200, clientY: 50 + 150, button: 0, buttons: 1, detail: 1 });
  const fixedClick = ws.sent[ws.sent.length - 1];
  assert.equal(fixedClick.x, 400);
  assert.equal(fixedClick.y, 300);

  // 5. Verify curDpr !== cdpViewportDpr syncs even after lastLocalDpr was updated earlier,
  // and verify cdpViewportW/H/Dpr reset cleanly on lock teardown & cross-Pod dispose.
  vm.runInContext('applyPodPreviewViewportSpec(sidebarPodPreview(), { viewportMode: "responsive" }, { skipCdpSend: true })', sandbox);
  assert.equal(vm.runInContext("sidebarPodPreview().cdpViewportDpr", sandbox), 1);
  // Even without a new localDprChanged edge (win.devicePixelRatio is already 2 === lastLocalDpr),
  // ResizeObserver / applyPodPreviewStageLayout detects curDpr (2) !== cdpViewportDpr (1) and syncs!
  resizeObserverCb();
  flushTimeouts();
  assert.equal(ws.sent[ws.sent.length - 1].dpr, 2);

  vm.runInContext('teardownPodPreviewForLock(sidebarPodPreview(), "pod-1")', sandbox);
  assert.equal(vm.runInContext("sidebarPodPreview().cdpViewportW", sandbox), 0);
  assert.equal(vm.runInContext("sidebarPodPreview().cdpViewportH", sandbox), 0);
  assert.equal(vm.runInContext("sidebarPodPreview().cdpViewportDpr", sandbox), 1);

  vm.runInContext('sidebarPodPreview().podId = "pod-1"; sidebarPodPreview().cdpViewportW = 999; sidebarPodPreview().cdpViewportH = 777; sidebarPodPreview().cdpViewportDpr = 2;', sandbox);
  vm.runInContext('disposeOtherPodPreview(sidebarPodPreview(), "pod-2")', sandbox);
  assert.equal(vm.runInContext("sidebarPodPreview().cdpViewportW", sandbox), 0);
  assert.equal(vm.runInContext("sidebarPodPreview().cdpViewportH", sandbox), 0);
  assert.equal(vm.runInContext("sidebarPodPreview().cdpViewportDpr", sandbox), 1);
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SECTION_9C="+appJS[s9Start:s9End])
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("HiDPI Pod Preview VM test failed: %v\n%s", err, string(out))
	}
}

func TestIsomorphicTileDropSuppression(t *testing.T) {
	h := Handler()
	req := httptest.NewRequest(http.MethodGet, "/app.js", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js: status = %d", rec.Code)
	}
	appJS := rec.Body.String()

	for _, want := range []string{
		"function wsTileTreeShape(node)",
		"function isWsTileDropNoOp(root, draggedTool, targetTileId, zone",
	} {
		if !strings.Contains(appJS, want) {
			t.Fatalf("app.js missing %q", want)
		}
	}
	for _, want := range []string{
		"function chatTileTreeShape(node)",
		"function isChatTileDropNoOp(root, draggedBotId, targetTileId, zone",
	} {
		if !strings.Contains(tilesScriptForVM(t), want) {
			t.Fatalf("tiles.js missing %q", want)
		}
	}

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for isomorphic tile drop VM test")
	}

	sliceSection := func(startMarker, endMarker string) string {
		t.Helper()
		s := strings.Index(appJS, startMarker)
		if s < 0 {
			t.Fatalf("missing start marker %q", startMarker)
		}
		e := strings.Index(appJS[s:], endMarker)
		if e <= 0 {
			t.Fatalf("missing end marker %q after %q", endMarker, startMarker)
		}
		return appJS[s : s+e]
	}

	section1b := tilesScriptForVM(t) + "\n" + sliceSection("// 1b. Recursive Binary Split Tree", "hydrateTileLayout();")
	section1c := sliceSection("// 1c. Right Sidebar Singleton Tiling", "function computeChatTilingCollapsed()")
	chatDragSection := sliceSection("function clearSidebarReorderHighlights()", "function setupChatTileResizers()")
	wsDragSection := sliceSection("let activeWsToolDrag = null;", "function setupWorkspaceTreeResizer()")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

function makeClassList(initial = []) {
  const set = new Set(initial);
  return {
    add(...xs) { xs.forEach((x) => set.add(x)); },
    remove(...xs) { xs.forEach((x) => set.delete(x)); },
    toggle(x, force) {
      const on = force === undefined ? !set.has(x) : Boolean(force);
      if (on) set.add(x); else set.delete(x);
      return on;
    },
    contains(x) { return set.has(x); },
  };
}

function makeEventTarget() {
  const listeners = new Map();
  return {
    addEventListener(type, fn) {
      if (!listeners.has(type)) listeners.set(type, []);
      listeners.get(type).push(fn);
    },
    dispatch(type, event) {
      for (const fn of listeners.get(type) || []) fn(event);
      return event;
    },
  };
}

function makeDataTransfer() {
  const data = new Map();
  return {
    effectAllowed: "all",
    dropEffect: "uninitialized",
    get types() { return [...data.keys()]; },
    setData(mime, val) { data.set(mime, String(val)); },
    getData(mime) { return data.get(mime) || ""; },
  };
}

function makeDragEvent(target, clientX, clientY, dataTransfer) {
  return {
    target,
    clientX,
    clientY,
    dataTransfer,
    defaultPrevented: false,
    preventDefault() { this.defaultPrevented = true; },
    stopPropagation() {},
  };
}

const RECT = { left: 0, top: 0, width: 200, height: 200 };
const ZONES_XY = {
  top: [100, 10],
  bottom: [100, 190],
  left: [10, 100],
  right: [190, 100],
  center: [100, 100],
};

function makeWsTileEl(id, tool) {
  const overlay = { hidden: true, innerHTML: "", dataset: {}, parentElement: null };
  const headEl = {
    dataset: { wsDragTool: tool },
    classList: makeClassList(["ws-tile-head"]),
    closest(sel) {
      if (sel === ".ws-tile-head[data-ws-drag-tool]") return headEl;
      if (sel === ".ws-tile" || sel === ".ws-tile[data-ws-tile-id]" || sel === ".ws-tile[data-ws-tool]") return tileEl;
      return null;
    },
  };
  const tileEl = {
    dataset: { wsTileId: id, wsTool: tool },
    classList: makeClassList(["ws-tile"]),
    headEl,
    overlay,
    getBoundingClientRect: () => RECT,
    querySelector(sel) { return sel === ".ws-tile-drop-overlay" ? overlay : null; },
    closest(sel) {
      if (sel === ".ws-tile" || sel === ".ws-tile[data-ws-tile-id]" || sel === ".ws-tile[data-ws-tool]") return tileEl;
      return null;
    },
  };
  overlay.parentElement = tileEl;
  return tileEl;
}

const pillBtns = new Map();
for (const tool of ["files", "terminal", "preview"]) {
  const btn = {
    dataset: { wsDragTool: tool },
    classList: makeClassList(["ws-view-pill-btn"]),
    closest(sel) { return sel === ".ws-view-pill-btn[data-ws-drag-tool]" ? btn : null; },
  };
  pillBtns.set(tool, btn);
}

function makeChatTileEl(id, botId) {
  const overlay = { hidden: true, innerHTML: "", dataset: {}, parentElement: null };
  const headEl = {
    dataset: { tileDragBotId: botId },
    classList: makeClassList(["chat-tile-head"]),
    closest(sel) {
      if (sel === ".chat-tile-head[data-tile-drag-bot-id]") return headEl;
      if (sel === ".chat-tile" || sel === ".chat-tile[data-tile-id]") return tileEl;
      return null;
    },
  };
  const tileEl = {
    dataset: { tileId: id, botId },
    classList: makeClassList(["chat-tile"]),
    headEl,
    overlay,
    getBoundingClientRect: () => RECT,
    querySelector(sel) { return sel === ".chat-tile-drop-overlay" ? overlay : null; },
    closest(sel) { return sel === ".chat-tile" || sel === ".chat-tile[data-tile-id]" ? tileEl : null; },
  };
  overlay.parentElement = tileEl;
  return tileEl;
}

function makeSidebarBotRow(botId, podId = "pod-1") {
  const row = {
    dataset: { botDragId: botId, botPodId: podId },
    classList: makeClassList(["bot-row"]),
    getBoundingClientRect: () => ({ top: 0, left: 0, width: 200, height: 36 }),
    closest(sel) { return sel === ".bot-row[data-bot-drag-id]" ? row : null; },
  };
  return row;
}

const wsPane = Object.assign(makeEventTarget(), {
  hidden: false,
  clientWidth: 480,
  classList: makeClassList(),
  tiles: [],
  contains: () => true,
  querySelector(sel) {
    if (sel === ".ws-tile[data-ws-tile-id]") return this.tiles[0] || null;
    if (sel === "#ws-tile-root") return this;
    return null;
  },
});
const shellEl = makeEventTarget();
const mainEl = Object.assign(makeEventTarget(), {
  hidden: false,
  clientWidth: 960,
  classList: makeClassList(),
  tiles: [],
  contains: () => true,
});
const sidebarSlot = Object.assign(makeEventTarget(), { contains: () => true });
const docTarget = Object.assign(makeEventTarget(), {
  hidden: false,
  body: { classList: makeClassList() },
  documentElement: { clientWidth: 1440 },
  getElementById: (id) => (id === "sidebar-pods-slot" ? sidebarSlot : null),
  querySelector: (sel) => (sel === ".shell" ? shellEl : null),
  querySelectorAll: () => [],
});
const winTarget = Object.assign(makeEventTarget(), { innerWidth: 1440 });

const store = new Map();
let storageWrites = 0;
let focusedCalls = [];
const botsById = new Map([
  ["bot-a", { id: "bot-a", name: "Alpha", pod_id: "pod-1" }],
  ["bot-b", { id: "bot-b", name: "Bravo", pod_id: "pod-1" }],
  ["bot-c", { id: "bot-c", name: "Charlie", pod_id: "pod-1" }],
  ["bot-d", { id: "bot-d", name: "Delta", pod_id: "pod-1" }],
]);
const pod1 = { id: "pod-1", locked: false, bots: [...botsById.values()] };

const sandbox = {
  CHAT_TILE_LAYOUT_KEY: "ratchet.chatTileLayout",
  CHAT_TILE_RATIO_MIN: 0.15,
  CHAT_TILE_RATIO_MAX: 0.85,
  CHAT_TILE_RESIZER_PX: 5,
  WS_TILE_LAYOUT_KEY: "ratchet.wsTileLayout",
  WS_TILE_RATIO_MIN: 0.15,
  WS_TILE_RATIO_MAX: 0.85,
  WS_TILE_WIDE_SPLIT_MIN_PX: 720,
  WS_TILE_RESIZER_PX: 5,
  WS_TOOL_DRAG_MIME: "application/x-ratchet-ws-tool",
  TILE_BOT_DRAG_MIME: "application/x-ratchet-tile-bot",
  TILE_TOOL_DRAG_MIME: "application/x-ratchet-tile-tool",
  BOT_DRAG_MIME: "application/x-ratchet-bot",
  POD_DRAG_MIME: "application/x-ratchet-pod",
  tileNodeSeq: 0,
  wsTileNodeSeq: 0,
  lastPointerDownInIconBtn: false,
  activeSidebarDrag: null,
  voice: { state: "idle", target: null },
  window: winTarget,
  document: docTarget,
  requestAnimationFrame: (fn) => fn(),
  state: {
    pods: [pod1],
    tileRoot: null,
    focusedTileId: "",
    tileCollapsed: false,
    selectedBotId: "bot-a",
    mountedBotId: "bot-a",
    wsTileRoot: null,
    wsLastFocusedTool: "files",
    podPreviewEnabled: true,
    podPreviewCdpEnabled: true,
    workspaceSplitPx: null,
  },
  $: (sel) => (sel === "#workspace-pane" ? wsPane : sel === "#main" ? mainEl : null),
  $$: (sel) => {
    if (sel === "#workspace-pane .ws-tile-drop-overlay") return wsPane.tiles.map((t) => t.overlay);
    if (sel === "#workspace-pane .ws-tile.is-tile-dragging") return wsPane.tiles.filter((t) => t.classList.contains("is-tile-dragging"));
    if (sel === "#workspace-pane .ws-tile") return wsPane.tiles;
    if (sel === ".ws-view-pill-btn.is-ws-dragging") return [...pillBtns.values()].filter((b) => b.classList.contains("is-ws-dragging"));
    if (sel === "#main .chat-tile-drop-overlay") return mainEl.tiles.map((t) => t.overlay);
    if (sel === "#main .chat-tile.is-tile-dragging") return mainEl.tiles.filter((t) => t.classList.contains("is-tile-dragging"));
    return [];
  },
  esc: (s) => String(s ?? ""),
  escAttr: (s) => String(s ?? ""),
  storageGet: (k) => (store.has(k) ? store.get(k) : null),
  storageSet: (k, v) => { storageWrites++; store.set(k, String(v)); },
  storageRemove: (k) => { storageWrites++; store.delete(k); },
  isNarrowWorkspace: () => false,
  applyWorkspaceLayout: () => {},
  syncWorkspacePane: () => {},
  syncResponsiveChatTiling: () => {},
  syncWsSplitRatiosInPlace: () => {},
  syncFilesLayoutClasses: () => {},
  fitActiveTerminal: () => {},
  selectedBot: () => botsById.get(sandbox.state.selectedBotId) || null,
  updateThreadHead: () => {},
  findBot: (id) => botsById.get(id) || null,
  isTaskBot: () => false,
  findParentBot: () => null,
  findPodForBot: (id) => (botsById.has(id) ? pod1 : null),
  isPodLocked: (p) => Boolean(p && p.locked),
  botLabel: (b) => (b && b.name) || "Bot",
  taskTitle: (b) => (b && b.name) || "Task",
  getFocusedTileEl: () => mainEl.tiles.find((t) => t.dataset.tileId === sandbox.state.focusedTileId) || mainEl.tiles[0] || null,
  focusTile: (id) => { focusedCalls.push(id); sandbox.state.focusedTileId = id; },
  captureAllVisibleComposerDrafts: () => {},
  syncFocusedSelectionFromTileTree: () => {},
  isBotVisibleInTiles: () => true,
  finishVoice: () => {},
  persistSelectedBot: () => {},
  syncBotHash: () => {},
  getVisibleTileBotIds: () => [],
  markBotRead: () => {},
  pruneUnfocusedAutoTts: () => {},
  renderSidebar: () => {},
  renderMain: () => {},
  ensureVisibleTileThreadsLoaded: async () => {},
  syncTwaPttArm: () => {},
  sendPresence: () => {},
  api: async () => ({}),
  toast: () => {},
  refreshPods: async () => {},
  toolTileKindLabel: (k) => (k === "terminal" ? "Terminal" : "Tool"),
};

vm.createContext(sandbox);
vm.runInContext(process.env.SECTION_1B, sandbox);
vm.runInContext(process.env.SECTION_1C, sandbox);
vm.runInContext(process.env.CHAT_DRAG, sandbox);
vm.runInContext(process.env.WS_DRAG, sandbox);
vm.runInContext("wireSidebarReorder(); wireChatTileDragAndFocus(); setupWorkspaceTileDragAndResizers();", sandbox);

// 1. Workspace 2-tile vertical (resized 60/40) & horizontal:
const wsV60 = {
  type: "split", id: "ws-s1", dir: "vertical", ratio: 0.6,
  a: { type: "leaf", id: "ws-f", tool: "files" },
  b: { type: "leaf", id: "ws-t", tool: "terminal" },
};
const wsSeqBefore = sandbox.wsTileNodeSeq;
assert.equal(sandbox.isWsTileDropNoOp(wsV60, "files", "ws-t", "top"), true);
for (const z of ["center", "bottom", "left", "right"]) {
  assert.equal(sandbox.isWsTileDropNoOp(wsV60, "files", "ws-t", z), false);
}
assert.equal(sandbox.isWsTileDropNoOp(wsV60, "terminal", "ws-f", "bottom"), true);

const wsH65 = { ...wsV60, dir: "horizontal", ratio: 0.65 };
assert.equal(sandbox.isWsTileDropNoOp(wsH65, "files", "ws-t", "left"), true);
for (const z of ["center", "right", "top", "bottom"]) {
  assert.equal(sandbox.isWsTileDropNoOp(wsH65, "files", "ws-t", z), false);
}
assert.equal(sandbox.wsTileNodeSeq, wsSeqBefore);

// 2. Workspace 3-tile non-isomorphic vs isomorphic + unopened tool:
const ws3TopSpan = {
  type: "split", id: "s1", dir: "vertical", ratio: 0.5,
  a: { type: "leaf", id: "ws-f", tool: "files" },
  b: {
    type: "split", id: "s2", dir: "horizontal", ratio: 0.5,
    a: { type: "leaf", id: "ws-t", tool: "terminal" },
    b: { type: "leaf", id: "ws-p", tool: "preview" },
  },
};
assert.equal(sandbox.isWsTileDropNoOp(ws3TopSpan, "files", "ws-t", "top"), false);
assert.equal(sandbox.isWsTileDropNoOp(ws3TopSpan, "terminal", "ws-p", "left"), true);

const ws3LeftCol = {
  type: "split", id: "s1", dir: "horizontal", ratio: 0.5,
  a: {
    type: "split", id: "s2", dir: "vertical", ratio: 0.5,
    a: { type: "leaf", id: "ws-f", tool: "files" },
    b: { type: "leaf", id: "ws-t", tool: "terminal" },
  },
  b: { type: "leaf", id: "ws-p", tool: "preview" },
};
assert.equal(sandbox.isWsTileDropNoOp(ws3LeftCol, "files", "ws-t", "top"), true);
for (const z of ["top", "bottom", "left", "right", "center"]) {
  assert.equal(sandbox.isWsTileDropNoOp(wsV60, "preview", "ws-t", z), false);
}

// 3. Workspace DOM dragover & drop (header drag + topbar pill drag):
const filesTile = makeWsTileEl("ws-f", "files");
const termTile = makeWsTileEl("ws-t", "terminal");
wsPane.tiles = [filesTile, termTile];
sandbox.state.wsTileRoot = wsV60;
storageWrites = 0;

for (const dragSource of [filesTile.headEl, pillBtns.get("files")]) {
  const dt = makeDataTransfer();
  docTarget.dispatch("dragstart", makeDragEvent(dragSource, 10, 10, dt));
  const evValid = wsPane.dispatch("dragover", makeDragEvent(termTile, ...ZONES_XY.bottom, dt));
  assert.equal(evValid.defaultPrevented, true);
  assert.equal(termTile.overlay.hidden, false);

  const evIso = wsPane.dispatch("dragover", makeDragEvent(termTile, ...ZONES_XY.top, dt));
  assert.equal(evIso.defaultPrevented, false);
  assert.equal(dt.dropEffect, "none");
  assert.equal(termTile.overlay.hidden, true);

  wsPane.dispatch("drop", makeDragEvent(termTile, ...ZONES_XY.top, dt));
  assert.equal(sandbox.state.wsTileRoot.ratio, 0.6);
  assert.equal(storageWrites, 0);
  docTarget.dispatch("dragend", makeDragEvent(dragSource, 0, 0, dt));
}

// 4. Chat tiles 2-tile & 3-tile + DOM dragover/drop (header drag + sidebar bot drag + self-drop focus):
const chat3TopSpan = {
  type: "split", id: "cs1", dir: "vertical", ratio: 0.45,
  a: { type: "leaf", id: "ca", botId: "bot-a" },
  b: {
    type: "split", id: "cs2", dir: "horizontal", ratio: 0.5,
    a: { type: "leaf", id: "cb", botId: "bot-b" },
    b: { type: "leaf", id: "cc", botId: "bot-c" },
  },
};
assert.equal(sandbox.isChatTileDropNoOp(chat3TopSpan, "bot-a", "cb", "top"), false);
assert.equal(sandbox.isChatTileDropNoOp(chat3TopSpan, "bot-b", "cc", "left"), true);

const chat3LeftCol = {
  type: "split", id: "cs1", dir: "horizontal", ratio: 0.5,
  a: {
    type: "split", id: "cs2", dir: "vertical", ratio: 0.6,
    a: { type: "leaf", id: "ca", botId: "bot-a" },
    b: { type: "leaf", id: "cb", botId: "bot-b" },
  },
  b: { type: "leaf", id: "cc", botId: "bot-c" },
};
assert.equal(sandbox.isChatTileDropNoOp(chat3LeftCol, "bot-a", "cb", "top"), true);

const chatA = makeChatTileEl("ca", "bot-a");
const chatB = makeChatTileEl("cb", "bot-b");
mainEl.tiles = [chatA, chatB];
sandbox.state.tileRoot = {
  type: "split", id: "cs-h", dir: "horizontal", ratio: 0.7,
  a: { type: "leaf", id: "ca", botId: "bot-a", podId: "pod-1" },
  b: { type: "leaf", id: "cb", botId: "bot-b", podId: "pod-1" },
};
sandbox.state.focusedTileId = "cb";
const sidebarRowA = makeSidebarBotRow("bot-a");

for (const kind of ["head", "sidebar"]) {
  const dt = makeDataTransfer();
  if (kind === "head") mainEl.dispatch("dragstart", makeDragEvent(chatA.headEl, 10, 10, dt));
  else sidebarSlot.dispatch("dragstart", makeDragEvent(sidebarRowA, 10, 10, dt));

  const evValid = mainEl.dispatch("dragover", makeDragEvent(chatB, ...ZONES_XY.right, dt));
  assert.equal(evValid.defaultPrevented, true);
  assert.equal(chatB.overlay.hidden, false);

  const evIso = mainEl.dispatch("dragover", makeDragEvent(chatB, ...ZONES_XY.left, dt));
  assert.equal(evIso.defaultPrevented, false);
  assert.equal(dt.dropEffect, "none");
  assert.equal(chatB.overlay.hidden, true);

  mainEl.dispatch("drop", makeDragEvent(chatB, ...ZONES_XY.left, dt));
  assert.equal(sandbox.state.tileRoot.ratio, 0.7);
  assert.equal(sandbox.state.focusedTileId, "cb");
  assert.equal(storageWrites, 0);

  docTarget.dispatch("dragend", makeDragEvent(chatA.headEl, 0, 0, dt));
  sidebarSlot.dispatch("dragend", makeDragEvent(sidebarRowA, 0, 0, dt));
}

// Sidebar self-drop onto unfocused tile focuses it without resetting ratio:
focusedCalls = [];
const dtSelf = makeDataTransfer();
sidebarSlot.dispatch("dragstart", makeDragEvent(sidebarRowA, 10, 10, dtSelf));
mainEl.dispatch("drop", makeDragEvent(chatA, ...ZONES_XY.center, dtSelf));
assert.deepEqual(focusedCalls, ["ca"]);
assert.equal(sandbox.state.tileRoot.ratio, 0.7);

// 5. A terminal tile in the grid moves by its title bar like a chat tile;
// isomorphic drops are suppressed, and the chat focus never moves to it.
function makeToolTileEl(id, kind) {
  const el = makeChatTileEl(id, "");
  el.dataset.toolKind = kind;
  el.headEl.dataset = { tileDragToolId: id };
  el.headEl.closest = (sel) => {
    if (sel === ".chat-tile-head[data-tile-drag-tool-id]") return el.headEl;
    if (sel === ".chat-tile" || sel === ".chat-tile[data-tile-id]") return el;
    return null;
  };
  return el;
}
const termT = makeToolTileEl("tt", "terminal");
mainEl.tiles = [chatA, termT];
sandbox.state.tileRoot = {
  type: "split", id: "cs-t", dir: "horizontal", ratio: 0.65,
  a: { type: "leaf", id: "ca", botId: "bot-a", podId: "pod-1" },
  b: { type: "leaf", id: "tt", kind: "terminal", podId: "pod-1" },
};
sandbox.state.focusedTileId = "ca";
sandbox.state.focusedToolTileId = "";
storageWrites = 0;
{
  const dt = makeDataTransfer();
  mainEl.dispatch("dragstart", makeDragEvent(termT.headEl, 10, 10, dt));
  assert.equal(dt.getData("application/x-ratchet-tile-tool"), "tt");
  const evIso = mainEl.dispatch("dragover", makeDragEvent(chatA, ...ZONES_XY.right, dt));
  assert.equal(evIso.defaultPrevented, false);
  assert.equal(chatA.overlay.hidden, true);
  const evOk = mainEl.dispatch("dragover", makeDragEvent(chatA, ...ZONES_XY.bottom, dt));
  assert.equal(evOk.defaultPrevented, true);
  assert.equal(chatA.overlay.hidden, false);
  const evSelf = mainEl.dispatch("dragover", makeDragEvent(termT, ...ZONES_XY.left, dt));
  assert.equal(evSelf.defaultPrevented, false);
  mainEl.dispatch("drop", makeDragEvent(chatA, ...ZONES_XY.right, dt));
  assert.equal(sandbox.state.tileRoot.ratio, 0.65, "isomorphic drop keeps the ratio");
  assert.equal(storageWrites, 0);
  docTarget.dispatch("dragend", makeDragEvent(termT.headEl, 0, 0, dt));
}
{
  const dt = makeDataTransfer();
  mainEl.dispatch("dragstart", makeDragEvent(termT.headEl, 10, 10, dt));
  mainEl.dispatch("drop", makeDragEvent(chatA, ...ZONES_XY.top, dt));
  assert.equal(sandbox.state.tileRoot.dir, "vertical");
  assert.equal(sandbox.state.tileRoot.a.id, "tt", "the terminal keeps its leaf id");
  assert.equal(sandbox.state.focusedTileId, "ca", "the chat keeps the focus");
  assert.equal(sandbox.state.focusedToolTileId, "tt");
  assert.ok(storageWrites > 0);
}
// A chat that is not open yet cannot replace a terminal tile.
{
  const dt = makeDataTransfer();
  sidebarSlot.dispatch("dragstart", makeDragEvent(makeSidebarBotRow("bot-c"), 10, 10, dt));
  const ev = mainEl.dispatch("dragover", makeDragEvent(termT, ...ZONES_XY.center, dt));
  assert.equal(ev.defaultPrevented, false);
  sidebarSlot.dispatch("dragend", makeDragEvent(sidebarRowA, 0, 0, dt));
}
// A chat dropped on a chat's edge takes the focus from a focused tool tile.
{
  sandbox.state.focusedToolTileId = "tt";
  const dt = makeDataTransfer();
  sidebarSlot.dispatch("dragstart", makeDragEvent(makeSidebarBotRow("bot-c"), 10, 10, dt));
  mainEl.dispatch("drop", makeDragEvent(chatA, ...ZONES_XY.bottom, dt));
  const dropped = sandbox.findTileLeafByBotId(sandbox.state.tileRoot, "bot-c");
  assert.ok(dropped, "the dropped chat is in the grid");
  assert.equal(sandbox.state.focusedTileId, dropped.id, "the dropped chat has the focus");
  assert.equal(sandbox.state.focusedToolTileId, "", "the tool tile lets go of its focus");
  sidebarSlot.dispatch("dragend", makeDragEvent(sidebarRowA, 0, 0, dt));
}
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(
		os.Environ(),
		"SECTION_1B="+section1b,
		"SECTION_1C="+section1c,
		"CHAT_DRAG="+chatDragSection,
		"WS_DRAG="+wsDragSection,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Isomorphic tile drop VM test failed: %v\n%s", err, string(out))
	}
}

func TestFailedToolStepsStayInsideStepsDrawerUI(t *testing.T) {
	h := Handler()
	req := httptest.NewRequest(http.MethodGet, "/app.js", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js: status = %d", rec.Code)
	}
	appJS := rec.Body.String()

	sReq := httptest.NewRequest(http.MethodGet, "/styles.css", nil)
	sRec := httptest.NewRecorder()
	h.ServeHTTP(sRec, sReq)
	if sRec.Code != http.StatusOK {
		t.Fatalf("GET /styles.css: status = %d", sRec.Code)
	}
	stylesCSS := sRec.Body.String()

	for _, want := range []string{".steps-fail-count", ".step-status.failed"} {
		if !strings.Contains(stylesCSS, want) {
			t.Fatalf("styles.css missing %q", want)
		}
	}
	for _, banned := range []string{".tool-fail-card", ".tool-fail-resolve-btn", ".turn-failures"} {
		if strings.Contains(stylesCSS, banned) {
			t.Fatalf("styles.css must not contain retired %q styles", banned)
		}
	}
	for _, banned := range []string{
		`renderTurnFailures`,
		`resolveToolErrorManually`,
		`tool-fail-card`,
		`resolve-tool-error`,
		`resolve_tool_error`,
		`openToolFailures`,
		`resolvingToolErrors`,
	} {
		if strings.Contains(appJS, banned) {
			t.Fatalf("app.js must not contain retired %q", banned)
		}
	}

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for failed tool steps UI VM test")
	}

	sliceSection := func(startMarker, endMarker string) string {
		t.Helper()
		s := strings.Index(appJS, startMarker)
		if s < 0 {
			t.Fatalf("missing start marker %q", startMarker)
		}
		e := strings.Index(appJS[s:], endMarker)
		if e <= 0 {
			t.Fatalf("missing end marker %q after %q", endMarker, startMarker)
		}
		return appJS[s : s+e]
	}

	escSection := sliceSection("const ESC_MAP =", "function num(")
	timelineSection := sliceSection("function isStepMessage(m)", "function eventBadge(m, pod)")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

function prettyArgs(raw) {
  if (!raw) return "";
  try { return JSON.stringify(JSON.parse(raw), null, 2); } catch { return String(raw); }
}

const threads = new Map();

function renderBotTurnHTML(botId) {
  const thread = threads.get(botId) || { messages: [] };
  const { items } = sandbox.buildTimelineItems(thread, { attachTrailingToStream: false });
  return items.map((it) => {
    if (it.kind === "activity") return sandbox.renderActivityStrip(it.steps, { inFlight: false, botId });
    if (it.kind === "assistant_turn") {
      return sandbox.renderTurnHeaderAndDrawers({
        steps: it.steps,
        botId,
        turnKey: "msg-" + it.msg.seq,
        createdAt: it.msg.created_at,
      });
    }
    return "";
  }).join("");
}

const sandbox = {
  prettyArgs,
  fmtShortWhen: () => "12:00",
  fmtDate: () => "2026-12-16",
  splitShowFilePathTarget: (p, sl, el, a) => ({ path: p, startLine: sl, endLine: el, anchor: a }),
  normalizePodPreviewPath: (p) => p || "/",
  isAnyPodPreviewEnabled: () => true,
  state: {
    selectedBotId: "bot-1",
    openGroups: new Set(),
    openThoughts: new Set(),
    tallDrawers: false,
  },
};

vm.createContext(sandbox);
vm.runInContext(process.env.ESC_SECTION, sandbox);
vm.runInContext(process.env.TIMELINE_SECTION, sandbox);

function assertNoNestedButtons(html) {
  const tokenRe = /<\/?button\b[^>]*>/gi;
  let depth = 0;
  let m;
  while ((m = tokenRe.exec(html)) !== null) {
    if (m[0].startsWith("</")) {
      depth--;
      assert.ok(depth >= 0, "unmatched </button> in: " + html);
    } else {
      depth++;
      assert.equal(depth, 1, "nested <button> inside <button> detected in: " + html);
    }
  }
  assert.equal(depth, 0, "unclosed <button> in: " + html);
}

// 1. Turn with 3 tool calls (2 failed, 1 succeeded) + interim commentary:
threads.set("bot-1", {
  messages: [
    {
      seq: 1, role: "assistant", event_type: "assistant_reply",
      content: "Checking tooling before running the build.",
      tool_calls: [
        { id: "call_1", type: "function", function: { name: "bash", arguments: JSON.stringify({ command: "jq --version" }) } },
        { id: "call_2", type: "function", function: { name: "read_file", arguments: JSON.stringify({ path: "/workspace/missing.txt" }) } },
        { id: "call_3", type: "function", function: { name: "bash", arguments: JSON.stringify({ command: "echo ok" }) } },
      ],
    },
    { seq: 2, role: "tool", event_type: "tool_result", tool_call_id: "call_1", content: "exit_code: 127\njq: command not found\nmore detail" },
    { seq: 3, role: "tool", event_type: "tool_result", tool_call_id: "call_2", content: "error: open /workspace/missing.txt: no such file" },
    { seq: 4, role: "tool", event_type: "tool_result", tool_call_id: "call_3", content: "exit_code: 0\nok" },
    { seq: 5, role: "assistant", event_type: "assistant_reply", content: "Recovered and finished." },
  ],
});

// Collapsed by default: no hoisted .tool-fail-card banners, subtle "· 2 failed" on Steps chip, interim note preserved.
const collapsed = renderBotTurnHTML("bot-1");
assertNoNestedButtons(collapsed);
assert.equal(collapsed.includes("tool-fail-card"), false, "failed tools must NOT hoist .tool-fail-card banners");
assert.equal(collapsed.includes("turn-failures"), false, "must NOT render .turn-failures container");
assert.equal(collapsed.includes("tool-fail-resolve-btn"), false, "must NOT render manual resolve button");
assert.ok(collapsed.includes('<span class="steps-count">3 steps</span>'), "Steps chip must show 3 steps: " + collapsed);
assert.ok(collapsed.includes('<span class="steps-fail-count">· 2 failed</span>'), "Steps chip must show subtle · 2 failed count: " + collapsed);
assert.ok(collapsed.includes("turn-interim-notes"), "interim commentary must remain visible outside Steps");
assert.ok(collapsed.includes("Checking tooling before running the build."), "interim commentary text preserved");
assert.equal(collapsed.includes("jq: command not found"), false, "failed tool output must stay inside collapsed Steps drawer");

// Expanded Steps drawer shows failed badges and output cleanly inside the drawer.
sandbox.state.openGroups.add("act:bot-1:1");
const expanded = renderBotTurnHTML("bot-1");
assertNoNestedButtons(expanded);
assert.equal(expanded.includes("tool-fail-card"), false, "even when Steps is expanded, no hoisted .tool-fail-card");
assert.ok(expanded.includes("turn-drawer steps"), "expanded Steps drawer rendered");
assert.ok(expanded.includes('class="step-status failed">✕ exit 127</span>'), "bash failed exit code badge inside Steps: " + expanded);
assert.ok(expanded.includes('class="step-status failed">✕ failed</span>'), "tool error badge inside Steps: " + expanded);
assert.ok(expanded.includes('class="step-status done">✓</span>'), "successful step shows done badge inside Steps");
assert.ok(expanded.includes("jq: command not found"), "failed bash output visible inside expanded Steps drawer");
assert.ok(expanded.includes("open /workspace/missing.txt: no such file"), "failed read_file output visible inside expanded Steps drawer");
sandbox.state.openGroups.clear();

// 2. Single failed step (including legacy tool_error_resolved column from old DB) stays inside Steps with "· 1 failed".
threads.set("bot-1", {
  messages: [
    {
      seq: 10, role: "assistant", event_type: "assistant_reply",
      tool_calls: [{ id: "call_legacy", type: "function", function: { name: "bash", arguments: JSON.stringify({ command: "false" }) } }],
    },
    {
      seq: 11, role: "tool", event_type: "tool_result", tool_call_id: "call_legacy",
      content: "exit_code: 1\nboom", tool_error_resolved: true, tool_error_resolution: "Legacy note",
    },
    { seq: 12, role: "assistant", event_type: "assistant_reply", content: "Done." },
  ],
});
const oneFail = renderBotTurnHTML("bot-1");
assert.equal(oneFail.includes("tool-fail-card"), false, "legacy resolved row must NOT hoist .tool-fail-card");
assert.ok(oneFail.includes('<span class="steps-fail-count">· 1 failed</span>'), "single failure shows · 1 failed: " + oneFail);

// 3. Turn with zero failed tool calls omits .steps-fail-count and has-failures.
threads.set("bot-1", {
  messages: [
    {
      seq: 20, role: "assistant", event_type: "assistant_reply",
      tool_calls: [{ id: "call_ok", type: "function", function: { name: "bash", arguments: JSON.stringify({ command: "true" }) } }],
    },
    { seq: 21, role: "tool", event_type: "tool_result", tool_call_id: "call_ok", content: "exit_code: 0\n" },
    { seq: 22, role: "assistant", event_type: "assistant_reply", content: "All green." },
  ],
});
const zeroFail = renderBotTurnHTML("bot-1");
assert.equal(zeroFail.includes("steps-fail-count"), false, "clean turn must not show .steps-fail-count");
assert.equal(zeroFail.includes("has-failures"), false, "clean turn must not set has-failures class");

// 4. Orphan failed tool result & XSS escaping inside expanded Steps drawer:
threads.set("bot-1", {
  messages: [
    { seq: 30, role: "tool", event_type: "tool_result", tool_call_id: "", content: "error: <script>alert(1)</script><img src=x onerror=alert(2)>" },
  ],
});
const orphanCollapsed = renderBotTurnHTML("bot-1");
assert.equal(orphanCollapsed.includes("tool-fail-card"), false, "orphan failed tool result must NOT hoist banner");
assert.ok(orphanCollapsed.includes('<span class="steps-fail-count">· 1 failed</span>'), "orphan failed tool result counted on Steps chip");
sandbox.state.openGroups.add("act:bot-1:30");
const orphanExpanded = renderBotTurnHTML("bot-1");
assertNoNestedButtons(orphanExpanded);
assert.equal(orphanExpanded.includes("<script>"), false, "unescaped <script> leaked: " + orphanExpanded);
assert.equal(orphanExpanded.includes("<img src=x"), false, "unescaped <img> leaked: " + orphanExpanded);
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(
		os.Environ(),
		"ESC_SECTION="+escSection,
		"TIMELINE_SECTION="+timelineSection,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Failed tool steps UI VM test failed: %v\n%s", err, string(out))
	}
}

func TestSSHAccessPairingUI(t *testing.T) {
	h := Handler()
	req := httptest.NewRequest(http.MethodGet, "/app.js", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js: status = %d", rec.Code)
	}
	appJS := rec.Body.String()

	if !strings.Contains(appJS, `case "reset-ssh-pair-code":`) {
		t.Fatal("app.js missing reset-ssh-pair-code action handler")
	}

	startMarker := "// SSH Access (ProxyCommand) modal"
	endMarker := "const DEFAULT_TTS_PRONUNCIATIONS ="
	sIdx := strings.Index(appJS, startMarker)
	eIdx := strings.Index(appJS, endMarker)
	if sIdx < 0 || eIdx < 0 || eIdx <= sIdx {
		t.Fatalf("could not slice SSH Access section from app.js (sIdx=%d, eIdx=%d)", sIdx, eIdx)
	}
	sshSection := appJS[sIdx:eIdx]

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for SSH Access VM test")
	}

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

let nowMs = 1700000000000;
let timers = new Map();
let nextTimer = 1;
let clientsData = [];
let keysData = [];
let nextCodeSeq = 1;

const esc = (s) => String(s ?? "")
  .replace(/&/g, "&amp;")
  .replace(/</g, "&lt;")
  .replace(/>/g, "&gt;")
  .replace(/"/g, "&quot;")
  .replace(/'/g, "&#39;");
const escAttr = esc;

const countdownEl = { textContent: "" };
const labelInputEl = { value: "", focused: false, focus() { this.focused = true; } };
const slotEl = {
  _html: "",
  get innerHTML() { return this._html; },
  set innerHTML(v) { this._html = v; },
};
const modalBody = {
  _html: "",
  get innerHTML() { return this._html; },
  set innerHTML(v) {
    this._html = v;
    const m = v.match(/<div id="ssh-pair-slot">([\s\S]*?)<\/div>\s*<\/li>/);
    if (m) slotEl._html = m[1];
  },
};
const modalRoot = {
  querySelector(sel) {
    if (sel === ".modal-body") return modalBody;
    return null;
  },
};

const sandbox = {
  window: { location: { origin: "https://ratchet.example.com" } },
  Date: {
    now: () => nowMs,
    parse: (s) => Date.parse(s),
  },
  FormData: class {
    constructor(form) { this._m = form._fields; }
    get(k) { return this._m[k]; }
  },
  esc,
  escAttr,
  fmtDate: (s) => String(s || ""),
  field: (label, inputHTML, hint) =>
    "<div class=\"field\"><label>" + esc(label) + "</label>" + inputHTML + (hint ? "<div class=\"hint\">" + hint + "</div>" : "") + "</div>",
  selectedPod: () => ({ slug: "alpha" }),
  toast: () => {},
  confirm: () => true,
  setInterval: (fn) => { const id = nextTimer++; timers.set(id, fn); return id; },
  clearInterval: (id) => { timers.delete(id); },
  $: (sel) => {
    if (sel === "#modal-root") return modalRoot;
    if (sel === "#ssh-pair-slot") return slotEl;
    if (sel === "#ssh-pair-label-input") {
      return slotEl.innerHTML.includes('id="ssh-pair-label-input"') ? labelInputEl : null;
    }
    if (sel === "#ssh-pair-countdown") {
      return (slotEl.innerHTML.includes('id="ssh-pair-countdown"') || modalBody.innerHTML.includes('id="ssh-pair-countdown"'))
        ? countdownEl
        : null;
    }
    return null;
  },
  openModal: (_title, _html, opts) => {
    if (opts && opts.onMount) return opts.onMount(modalRoot);
  },
  api: async (url, opts = {}) => {
    if (url === "/api/ssh/clients" && !opts.method) return { clients: clientsData };
    if (url === "/api/ssh/keys" && !opts.method) return { keys: keysData };
    if (url === "/api/ssh/pair-code" && opts.method === "POST") {
      const code = "pair_" + (nextCodeSeq++);
      return {
        code,
        server_url: "https://ratchet.example.com",
        expires_at: new Date(nowMs + 5 * 60 * 1000).toISOString(),
      };
    }
    if (url.startsWith("/api/ssh/clients/") && opts.method === "DELETE") {
      const id = decodeURIComponent(url.slice("/api/ssh/clients/".length));
      clientsData = clientsData.filter((c) => c.id !== id);
      return { deleted: true };
    }
    if (url === "/api/ssh/keys" && opts.method === "POST") {
      keysData.push({ id: "k-new", name: opts.body.name, fingerprint: "abc123" });
      return { id: "k-new" };
    }
    throw new Error("unexpected api call: " + url);
  },
};

vm.createContext(sandbox);
vm.runInContext(process.env.SSH_SECTION, sandbox);

(async () => {
  // 1. Initial modal open ("Show, Not Say" before generating code):
  await vm.runInContext("reloadSSHAccessBody()", sandbox);
  const initialHTML = modalBody.innerHTML;

  // No placeholder <pair-code> command or "Click Generate Pair Code below":
  assert.equal(initialHTML.includes("<pair-code>"), false, "must not show placeholder <pair-code>");
  assert.equal(initialHTML.includes("&lt;pair-code&gt;"), false, "must not show escaped <pair-code>");
  assert.equal(initialHTML.includes("Click <strong>Generate Pair Code</strong> below"), false);

  // Step 2 contains #ssh-pair-slot with label input + Generate Pair Code button:
  const step2Idx = initialHTML.indexOf("Pair your workstation");
  const step3Idx = initialHTML.indexOf("Configure OpenSSH");
  const slotIdx = initialHTML.indexOf('id="ssh-pair-slot"');
  assert.ok(step2Idx > 0 && slotIdx > step2Idx && slotIdx < step3Idx, "#ssh-pair-slot must live inside Step 2");
  assert.ok(slotEl.innerHTML.includes('id="ssh-pair-label-input"'));
  assert.ok(slotEl.innerHTML.includes('data-action="generate-ssh-pair-code"'));

  // Section below setup steps is renamed to "🖥 Paired Workstations" and points up to Step 2:
  assert.ok(initialHTML.includes("🖥 Paired Workstations</h3>"));
  assert.equal(initialHTML.includes("Paired Workstations &amp; Setup"), false);
  assert.ok(initialHTML.includes("No paired workstations yet. Generate a pair code in Step 2 above to connect your first workstation."));

  // Only one ~/.ssh/config snippet exists (in Step 3):
  assert.equal((initialHTML.match(/Host \*\.ratchet/g) || []).length, 1);

  // 2. Click Generate Pair Code:
  labelInputEl.value = "MacBook <Pro>";
  await vm.runInContext("generateSSHPairCode()", sandbox);
  assert.ok(slotEl.innerHTML.includes('id="ssh-pair-code-text">pair_1</code>'));
  assert.ok(slotEl.innerHTML.includes('data-action="copy-ssh-pair-code"'));
  assert.ok(slotEl.innerHTML.includes('data-action="reset-ssh-pair-code"'));
  assert.ok(slotEl.innerHTML.includes("ratchet ssh-login https://ratchet.example.com --code pair_1"));
  assert.ok(slotEl.innerHTML.includes("~/.ssh/id_ed25519.pub"));
  assert.ok(slotEl.innerHTML.includes("~/.config/ratchet/ssh.json"));
  assert.ok(slotEl.innerHTML.includes("MacBook &lt;Pro&gt;"), "label must be HTML-escaped");
  assert.equal(slotEl.innerHTML.includes("Host *.ratchet"), false, "must not duplicate ~/.ssh/config snippet in Step 2");
  assert.equal(countdownEl.textContent, "Expires in 5:00");
  assert.equal(timers.size, 1);

  // Advance clock by 61s and verify countdown ticks:
  nowMs += 61000;
  for (const fn of timers.values()) fn();
  assert.equal(countdownEl.textContent, "Expires in 3:59");

  // 3. Reopen modal while code is still active -> preserves code & restarts timer:
  vm.runInContext("stopSSHPairCountdown()", sandbox);
  assert.equal(timers.size, 0);
  await vm.runInContext("reloadSSHAccessBody()", sandbox);
  assert.ok(modalBody.innerHTML.includes("ratchet ssh-login https://ratchet.example.com --code pair_1"));
  assert.equal((modalBody.innerHTML.match(/Host \*\.ratchet/g) || []).length, 1);
  assert.equal(timers.size, 1);

  // 4. Reset button returns Step 2 cleanly to label input + Generate Pair Code:
  labelInputEl.focused = false;
  vm.runInContext("resetSSHPairCode()", sandbox);
  assert.equal(timers.size, 0);
  assert.ok(slotEl.innerHTML.includes('id="ssh-pair-label-input"'));
  assert.equal(labelInputEl.focused, true);

  // 5. Expired code auto-clears on modal reopen:
  labelInputEl.value = "";
  await vm.runInContext("generateSSHPairCode()", sandbox);
  nowMs += 6 * 60 * 1000;
  await vm.runInContext("reloadSSHAccessBody()", sandbox);
  assert.ok(slotEl.innerHTML.includes('id="ssh-pair-label-input"'), "expired pair code should clear on reopen");

  // 6. Verify revoke-ssh-client, add-ssh-key, and XSS escaping on dynamic client/key lists:
  clientsData = [{ id: 'c"1', name: "<img onerror=1>", status: "active" }];
  await vm.runInContext("reloadSSHAccessBody()", sandbox);
  assert.ok(modalBody.innerHTML.includes("&lt;img onerror=1&gt;"));
  assert.ok(modalBody.innerHTML.includes('data-client-id="c&quot;1"'));

  await vm.runInContext('revokeSSHClient(\'c"1\')', sandbox);
  assert.ok(modalBody.innerHTML.includes("No paired workstations yet. Generate a pair code in Step 2 above to connect your first workstation."));

  const fakeForm = {
    _fields: { name: "YubiKey <1>", public_key: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest" },
    querySelector: () => null,
  };
  sandbox.fakeForm = fakeForm;
  await vm.runInContext("addSSHKey(fakeForm)", sandbox);
  assert.ok(modalBody.innerHTML.includes("YubiKey &lt;1&gt;"));
  assert.ok(modalBody.innerHTML.includes("SHA256:abc123"));
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`

	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SSH_SECTION="+sshSection)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("SSH Access pairing UI VM test failed: %v\n%s", err, string(out))
	}
}

func TestPodExtraPackagesBuildAndGating(t *testing.T) {
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for Pod Extra Packages UI VM test")
	}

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
	for _, selector := range []string{".pod-extra-packages-field", ".pod-packages-build-log", ".pill.error"} {
		if !strings.Contains(css, selector) {
			t.Fatalf("styles.css missing %s rule", selector)
		}
	}

	appJS := getAsset("/app.js")
	startMarker := "// 9a1b. Pod Extra Packages (apt) builder"
	endMarker := "// 9a2. Pod Binaries pane (mise toolchains + PATH scan)"
	sIdx := strings.Index(appJS, startMarker)
	eIdx := strings.Index(appJS, endMarker)
	if sIdx < 0 || eIdx < 0 || eIdx <= sIdx {
		t.Fatalf("could not slice Section 9a1b from app.js (sIdx=%d, eIdx=%d)", sIdx, eIdx)
	}
	pkgSection := appJS[sIdx:eIdx]

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

function esc(s) {
  return String(s ?? "")
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;");
}

let toasts = [];
let fetchCalls = [];
let nextFetchImpl = null;
let vmPaneLoads = 0;
let binPaneLoads = 0;

const inputEl = {
  value: "",
  readOnly: false,
  _listeners: {},
  addEventListener(ev, fn) { this._listeners[ev] = fn; },
  triggerInput() { if (this._listeners.input) this._listeners.input(); },
};
const btnEl = {
  disabled: false,
  dataset: {},
  textContent: "Build & Apply",
};
const clearBtnEl = {
  disabled: false,
  hidden: true,
};
const statusEl = {
  textContent: "Base image active",
  className: "pill reaped",
};
const logEl = {
  hidden: true,
  textContent: "",
  scrollTop: 0,
  get scrollHeight() { return this.textContent.length; },
};

const modalRoot = {
  querySelector(sel) {
    if (sel === "#pod-extra-packages-input") return inputEl;
    if (sel === "#pod-build-packages-btn") return btnEl;
    if (sel === "#pod-clear-packages-btn") return clearBtnEl;
    if (sel === "#pod-packages-build-status") return statusEl;
    if (sel === "#pod-packages-build-log") return logEl;
    return null;
  },
};

const podObj = {
  id: "pod-1",
  slug: "studio",
  owner_user_id: "u-alice",
  member_role: "owner",
  sandbox_image: "ratchet-sandbox:latest",
  extra_packages: [],
  encrypted: true,
  locked: false,
  vm_status: { state: "active", image: "ratchet-sandbox:latest" },
};

const sandbox = {
  TextDecoder,
  POD_LOCKED_EMOJI: "🔒",
  state: { me: { user: "u-alice", role: "user" }, pods: [podObj] },
  $: (sel) => (sel === "#modal-root" ? modalRoot : null),
  esc,
  escAttr: esc,
  isPodLocked: (p) => Boolean(p && p.encrypted && p.locked),
  toast: (msg, kind) => { toasts.push({ msg, kind }); },
  loadPodVMPane: () => { vmPaneLoads++; },
  loadPodBinariesPane: () => { binPaneLoads++; },
  fetch: async (url, opts) => {
    fetchCalls.push({ url, opts });
    return nextFetchImpl(url, opts);
  },
};

vm.createContext(sandbox);
vm.runInContext(process.env.PKG_SECTION, sandbox);

function makeChunkedNDJSONResponse(chunks) {
  const encoder = new TextEncoder();
  let idx = 0;
  return {
    ok: true,
    status: 200,
    body: {
      getReader() {
        return {
          async read() {
            if (idx >= chunks.length) return { done: true, value: undefined };
            const val = encoder.encode(chunks[idx++]);
            return { done: false, value: val };
          },
        };
      },
    },
  };
}

(async () => {
  // 1. Input parsing & strict Debian validation:
  const parsed = vm.runInContext('parsePodAptPackagesInput("emacs-nox, ffmpeg\\n  ripgrep  emacs-nox\\tsqlite3")', sandbox);
  assert.deepEqual(Array.from(parsed), ["emacs-nox", "ffmpeg", "ripgrep", "sqlite3"]);

  const okCheck = vm.runInContext('validatePodAptPackages(["emacs-nox", "g++", "python3.12-venv"])', sandbox);
  assert.equal(okCheck.ok, true);
  assert.deepEqual(Array.from(okCheck.packages), ["emacs-nox", "g++", "python3.12-venv"]);

  for (const bad of ["emacs-nox; rm -rf /", "--option", "pkg=1.0", "../foo", "UPPER", "a\nb"]) {
    sandbox.badItem = bad;
    const res = vm.runInContext("validatePodAptPackages([badItem])", sandbox);
    assert.equal(res.ok, false, "expected invalid package rejection for " + bad);
  }

  // 2. Non-owner gating (editor & viewer cannot see textarea/button or trigger build):
  podObj.member_role = "editor";
  const editorHTML = vm.runInContext("renderPodExtraPackagesSection(state.pods[0])", sandbox);
  assert.ok(editorHTML.includes('data-non-owner-packages="1"'));
  assert.ok(!editorHTML.includes("pod-extra-packages-input"));
  assert.ok(!editorHTML.includes('data-action="pod-build-packages"'));
  const editorBuilt = await vm.runInContext('buildPodPackages("pod-1")', sandbox);
  assert.equal(editorBuilt, false);
  assert.equal(fetchCalls.length, 0);

  // 3. Locked encrypted Pod gating:
  podObj.member_role = "owner";
  podObj.locked = true;
  const lockedHTML = vm.runInContext("renderPodExtraPackagesSection(state.pods[0])", sandbox);
  assert.ok(lockedHTML.includes('data-locked-packages="1"'));
  assert.ok(!lockedHTML.includes("pod-extra-packages-input"));
  const lockedBuilt = await vm.runInContext('buildPodPackages("pod-1")', sandbox);
  assert.equal(lockedBuilt, false);
  assert.equal(fetchCalls.length, 0);

  // 4. Unlocked owner render + live chunked NDJSON streaming + XSS-safe textContent log:
  podObj.locked = false;
  const ownerHTML = vm.runInContext("renderPodExtraPackagesSection(state.pods[0])", sandbox);
  assert.ok(ownerHTML.includes('id="pod-extra-packages-input"'));
  assert.ok(ownerHTML.includes('data-action="pod-build-packages"'));

  sandbox.modalRoot = modalRoot;
  vm.runInContext("wirePodExtraPackagesControls(modalRoot, state.pods[0])", sandbox);
  inputEl.value = "emacs-nox, ffmpeg";
  inputEl.triggerInput();
  assert.equal(btnEl.textContent, "Build & Apply");

  let sawBuildingMidStream = false;
  nextFetchImpl = async () => {
    sawBuildingMidStream = btnEl.disabled && btnEl.textContent === "Building…" && inputEl.readOnly;
    return makeChunkedNDJSONResponse([
      '{"type":"log","line":"Step 1/5 : FROM ratchet-sandbox:latest"}\n{"type":"log","line":"Mirror <script>alert(1)<',
      '/script> ok"}\n{"type":"done","image":"ratchet-pod-img-studio:latest","packages":["emacs-nox","ffmpeg"],"restarted":true}\n',
    ]);
  };

  const okBuild = await vm.runInContext('buildPodPackages("pod-1")', sandbox);
  assert.equal(okBuild, true);
  assert.equal(sawBuildingMidStream, true);
  assert.equal(fetchCalls.length, 1);
  assert.deepEqual(JSON.parse(fetchCalls[0].opts.body), { packages: ["emacs-nox", "ffmpeg"], restart: true });
  assert.deepEqual(Array.from(podObj.extra_packages), ["emacs-nox", "ffmpeg"]);
  assert.equal(podObj.vm_status.image, "ratchet-pod-img-studio:latest");
  assert.equal(podObj.vm_status.state, "reaped");
  assert.equal(btnEl.disabled, false);
  assert.equal(btnEl.textContent, "Rebuild");
  assert.equal(clearBtnEl.hidden, false);
  assert.ok(logEl.textContent.includes("Step 1/5 : FROM ratchet-sandbox:latest"));
  assert.ok(logEl.textContent.includes("Mirror <script>alert(1)</script> ok"));
  assert.equal(logEl.scrollTop, logEl.scrollHeight);
  assert.ok(vmPaneLoads >= 1 && binPaneLoads >= 1);

  // 5. Streamed error event preserves saved extra_packages and marks pill error:
  inputEl.value = "nonexistent-pkg";
  inputEl.triggerInput();
  assert.equal(btnEl.textContent, "Build & Apply");
  nextFetchImpl = async () => makeChunkedNDJSONResponse([
    '{"type":"log","line":"Reading package lists..."}\n',
    '{"type":"error","error":"E: Unable to locate package nonexistent-pkg"}\n',
  ]);
  const errBuild = await vm.runInContext('buildPodPackages("pod-1")', sandbox);
  assert.equal(errBuild, false);
  assert.deepEqual(Array.from(podObj.extra_packages), ["emacs-nox", "ffmpeg"]);
  assert.equal(statusEl.className, "pill error");
  assert.ok(logEl.textContent.includes("ERROR: E: Unable to locate package nonexistent-pkg"));

  // 6. Clearing textarea transitions button to "Clear & Reset" and reverts to base image:
  inputEl.value = "";
  inputEl.triggerInput();
  assert.equal(btnEl.textContent, "Clear & Reset");
  nextFetchImpl = async () => makeChunkedNDJSONResponse([
    '{"type":"log","line":"Cleared extra apt packages"}\n',
    '{"type":"done","image":"","packages":[],"restarted":true}\n',
  ]);
  const clearBuild = await vm.runInContext('buildPodPackages("pod-1")', sandbox);
  assert.equal(clearBuild, true);
  assert.deepEqual(Array.from(podObj.extra_packages), []);
  assert.equal(btnEl.textContent, "Build & Apply");
  assert.equal(clearBtnEl.hidden, true);
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`

	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "PKG_SECTION="+pkgSection)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Pod Extra Packages UI VM test failed: %v\n%s", err, string(out))
	}
}

func TestPodFirewallSettingsAndGating(t *testing.T) {
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for Pod Firewall UI VM test")
	}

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
	for _, selector := range []string{
		".pod-firewall-field",
		".pod-fw-rule-row",
		".pod-firewall-rules-wrap[hidden]",
		".pod-firewall-dns-toggle[hidden]",
		".pod-firewall-error",
		".pod-firewall-error[hidden]",
	} {
		if !strings.Contains(css, selector) {
			t.Fatalf("styles.css missing %s rule", selector)
		}
	}
	if strings.Contains(css, ".pod-firewall-actions") {
		t.Fatal("styles.css still contains removed .pod-firewall-actions rule")
	}

	appJS := getAsset("/app.js")
	for _, removed := range []string{
		"pod-apply-firewall-btn",
		"pod-apply-firewall",
		"applyPodFirewall",
		"podFirewallApplyInFlight",
		"Apply Firewall",
		"pod-firewall-actions",
	} {
		if strings.Contains(appJS, removed) {
			t.Fatalf("app.js still contains removed duplicate Apply Firewall token %q", removed)
		}
	}

	startMarker := "// 9a1b. Pod Extra Packages (apt) builder"
	endMarker := "// 9a2. Pod Binaries pane (mise toolchains + PATH scan)"
	sIdx := strings.Index(appJS, startMarker)
	eIdx := strings.Index(appJS, endMarker)
	if sIdx < 0 || eIdx < 0 || eIdx <= sIdx {
		t.Fatalf("could not slice Section 9a1b..9a1c from app.js (sIdx=%d, eIdx=%d)", sIdx, eIdx)
	}
	fwSection := appJS[sIdx:eIdx]

	switchStart := strings.Index(appJS, "function switchTab(el)")
	switchEnd := strings.Index(appJS, "// --- Pod modal")
	if switchStart < 0 || switchEnd <= switchStart {
		t.Fatalf("could not slice switchTab from app.js")
	}
	switchTabJS := appJS[switchStart:switchEnd]

	collectStart := strings.Index(appJS, "function collectPod(form)")
	collectEnd := strings.Index(appJS, "function collectBot(form)")
	if collectStart < 0 || collectEnd <= collectStart {
		t.Fatalf("could not slice collectPod from app.js")
	}
	collectPodJS := appJS[collectStart:collectEnd]

	saveStart := strings.Index(appJS, "async function savePod(form)")
	saveEnd := strings.Index(appJS, "function collectBotBody(form)")
	if saveStart < 0 || saveEnd <= saveStart {
		t.Fatalf("could not slice savePod from app.js")
	}
	savePodJS := appJS[saveStart:saveEnd]

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

function esc(s) {
  return String(s ?? "")
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;");
}

let toasts = [];
let apiCalls = [];
let nextApiImpl = async () => ({});
let modalClosed = false;
let podsRefreshed = 0;

function makeInputControl(initVal = "", extra = {}) {
  const listeners = {};
  return Object.assign({
    value: String(initVal),
    addEventListener(ev, fn) {
      if (!listeners[ev]) listeners[ev] = [];
      listeners[ev].push(fn);
    },
    emit(ev) {
      for (const fn of listeners[ev] || []) fn();
    },
    typeIn(v) {
      this.value = v;
      this.emit("input");
    },
    changeTo(v) {
      this.value = v;
      this.emit("change");
    },
  }, extra);
}

function makeRow(initRule = {}, kind = "allow", listObj = null) {
  const proto = String(initRule.protocol || "tcp").toLowerCase();
  const portDisabled = proto === "any" || proto === "icmp";
  const cidrEl = makeInputControl(initRule.cidr || "", { focus() {} });
  const protoEl = makeInputControl(proto);
  const portVal = portDisabled
    ? ""
    : initRule.port > 0
      ? initRule.port_end > initRule.port
        ? initRule.port + "-" + initRule.port_end
        : String(initRule.port)
      : "";
  const portEl = makeInputControl(portVal, { disabled: portDisabled });
  const commentEl = makeInputControl(initRule.comment || "");
  const removeBtn = {};
  const row = {
    kind,
    dataset: {},
    cidrEl,
    protoEl,
    portEl,
    commentEl,
    removeBtn,
    querySelector(sel) {
      if (sel === ".pod-fw-cidr") return cidrEl;
      if (sel === ".pod-fw-proto") return protoEl;
      if (sel === ".pod-fw-port") return portEl;
      if (sel === ".pod-fw-comment") return commentEl;
      if (sel === ".pod-fw-remove-btn") return removeBtn;
      return null;
    },
    remove() {
      if (listObj) {
        const idx = listObj.rows.indexOf(row);
        if (idx >= 0) listObj.rows.splice(idx, 1);
      }
    },
  };
  removeBtn.closest = (sel) => (sel === ".pod-fw-rule-row" ? row : null);
  return row;
}

function makeList(kind) {
  const list = {
    rows: [],
    innerHTML: "",
    querySelectorAll(sel) {
      return sel === ".pod-fw-rule-row" ? this.rows.slice() : [];
    },
    _createRow(defaultRule, k) {
      const r = makeRow(defaultRule, k, this);
      this.rows.push(r);
      return r;
    },
    _replaceRules(rules, k) {
      this.rows = (rules || []).map((rule) => makeRow(rule, k, this));
    },
  };
  return list;
}

const modeSel = {
  value: "standard",
  disabled: false,
  _listeners: {},
  addEventListener(ev, fn) { this._listeners[ev] = fn; },
  changeTo(v) {
    this.value = v;
    if (this._listeners.change) this._listeners.change();
  },
};
const dnsWrap = { hidden: true };
const dnsCb = { checked: true, disabled: false };
const noteEl = { textContent: "" };
const rulesWrap = { hidden: false };
const allowList = makeList("allow");
const denyList = makeList("deny");
const allowEmpty = { hidden: false };
const denyEmpty = { hidden: false };
const errEl = { hidden: true, textContent: "" };
const statusEl = { textContent: "Standard · Block LAN", className: "pill active" };

function makeTab(id, active) {
  const tab = {
    dataset: { tab: id },
    active: Boolean(active),
    classList: {
      toggle(cls, on) {
        if (cls === "active") tab.active = Boolean(on);
      },
    },
    closest(sel) {
      return sel === ".modal" ? modalEl : null;
    },
  };
  return tab;
}

const generalTab = makeTab("general", true);
const runtimeTab = makeTab("runtime", false);
const accessTab = makeTab("access", false);
const generalPane = { dataset: { pane: "general" }, hidden: false };
const runtimePane = { dataset: { pane: "runtime" }, hidden: true };
const accessPane = { dataset: { pane: "access" }, hidden: true };
const podFooter = { hidden: false };

const modalRoot = {
  querySelector(sel) {
    if (sel === ".modal") return modalEl;
    if (sel === '.tab[data-tab="general"]') return generalTab;
    if (sel === '.tab[data-tab="runtime"]') return runtimeTab;
    if (sel === '.tab[data-tab="access"]') return accessTab;
    if (sel === "[data-pod-form-footer]") return podFooter;
    if (sel === 'button[type="submit"][form="pod-settings-form"]') return activeExternalSubmitBtn;
    if (sel === "#pod-firewall-mode-select") return modeSel;
    if (sel === "#pod-firewall-dns-wrap") return dnsWrap;
    if (sel === "#pod-firewall-allow-dns") return dnsCb;
    if (sel === "#pod-firewall-mode-note") return noteEl;
    if (sel === "#pod-firewall-rules-wrap") return rulesWrap;
    if (sel === "#pod-fw-allow-list") return allowList;
    if (sel === "#pod-fw-deny-list") return denyList;
    if (sel === "#pod-fw-allow-empty") return allowEmpty;
    if (sel === "#pod-fw-deny-empty") return denyEmpty;
    if (sel === "#pod-firewall-error") return errEl;
    if (sel === "#pod-firewall-status") return statusEl;
    return null;
  },
  querySelectorAll(sel) {
    if (sel === ".tab") return [generalTab, runtimeTab, accessTab];
    if (sel === "[data-pane]") return [generalPane, runtimePane, accessPane];
    if (sel === ".pod-fw-rule-row") return [...allowList.rows, ...denyList.rows];
    return [];
  },
};

const modalEl = {
  querySelector(sel) { return modalRoot.querySelector(sel); },
  querySelectorAll(sel) { return modalRoot.querySelectorAll(sel); },
};

const submitBtn = { disabled: false, textContent: "Save Changes" };
let activeExternalSubmitBtn = submitBtn;

const podForm = {
  id: "pod-settings-form",
  dataset: { podId: "pod-1", form: "pod" },
  _values: {
    display_name: "Studio",
    slug: "studio",
    sandbox_image: "ratchet-sandbox:latest",
    idle_reap_seconds: "120",
  },
  fwControlsPresent: true,
  closest(sel) {
    return sel === ".modal" ? modalEl : null;
  },
  querySelector(sel) {
    if (sel === 'button[type="submit"]') return null;
    if (sel === '[name="allow_privileged"]') return { checked: false };
    if (sel === '[name="ssh_enabled"]') return { checked: true };
    if (sel === '[name="env"]') return this.fwControlsPresent ? { value: "" } : null;
    if (!this.fwControlsPresent && (sel.startsWith("#pod-firewall") || sel.startsWith("#pod-fw"))) {
      return null;
    }
    return modalRoot.querySelector(sel);
  },
  querySelectorAll(sel) {
    if (!this.fwControlsPresent && sel === ".pod-fw-rule-row") return [];
    return modalRoot.querySelectorAll(sel);
  },
};

const podObj = {
  id: "pod-1",
  slug: "studio",
  display_name: "Studio",
  owner_user_id: "u-alice",
  member_role: "owner",
  encrypted: true,
  locked: false,
  disabled_skills: ["web-search"],
  egress_policy: { mode: "standard" },
  vm_status: { state: "active", image: "ratchet-sandbox:latest" },
};

const sandbox = {
  FormData: class {
    constructor(f) { this._m = f._values || {}; }
    get(k) { return this._m[k] ?? null; }
  },
  POD_LOCKED_EMOJI: "🔒",
  newPodRestore: { file: null, submitting: false },
  state: { me: { user: "u-alice", role: "user" }, pods: [podObj], closedPods: new Set() },
  $: (sel) => (sel === "#modal-root" ? modalRoot : null),
  $$: (sel, root = modalRoot) => (root && typeof root.querySelectorAll === "function" ? root.querySelectorAll(sel) : []),
  esc,
  escAttr: esc,
  kvToObj: () => ({}),
  isPodLocked: (p) => Boolean(p && p.encrypted && p.locked),
  toast: (msg, kind) => { toasts.push({ msg, kind }); },
  closeModal: () => { modalClosed = true; },
  refreshPods: async () => { podsRefreshed++; },
  persistClosedPods: () => {},
  refreshOpenPodBotsPane: () => {},
  api: async (url, opts) => {
    apiCalls.push({ url, opts });
    return nextApiImpl(url, opts);
  },
};

vm.createContext(sandbox);
vm.runInContext(process.env.SWITCH_TAB, sandbox);
vm.runInContext(process.env.FW_SECTION, sandbox);
vm.runInContext(process.env.COLLECT_POD, sandbox);
vm.runInContext(process.env.SAVE_POD, sandbox);
sandbox.modalRoot = modalRoot;
sandbox.podForm = podForm;
sandbox.generalTab = generalTab;
sandbox.runtimeTab = runtimeTab;

(async () => {
  // 1. Port & CIDR client-side validation:
  assert.deepEqual(
    JSON.parse(JSON.stringify(vm.runInContext('parsePodFirewallPortInput("8000-8099", "tcp")', sandbox))),
    { ok: true, port: 8000, port_end: 8099 }
  );
  assert.equal(vm.runInContext('parsePodFirewallPortInput("80", "icmp").ok', sandbox), false);
  assert.equal(vm.runInContext('parsePodFirewallPortInput("9000-8000", "udp").ok', sandbox), false);

  for (const good of ["10.13.17.11", "10.13.17.11/32", "192.168.1.0/24", "0.0.0.0/0", "::/0", "fd00::1/128", "::ffff:10.13.17.11/128"]) {
    sandbox.cand = good;
    assert.equal(vm.runInContext("isValidPodFirewallCIDROrIP(cand)", sandbox), true, "expected valid: " + good);
  }
  for (const bad of ["10.0.0.1/33", "999.1.1.1", "example.com", "10.0.0.1; accept", "fe80::1%eth0", ""]) {
    sandbox.cand = bad;
    assert.equal(vm.runInContext("isValidPodFirewallCIDROrIP(cand)", sandbox), false, "expected invalid: " + bad);
  }

  // 1b. Canonical IPv4 & IPv6 (RFC 5952 + subnet masking + IPv4-mapped IPv6) diff normalization:
  for (const [rawCidr, wantCanon] of [
    ["10.13.17.11", "10.13.17.11/32"],
    ["192.168.1.99/24", "192.168.1.0/24"],
    ["2001:0db8:0000::1/64", "2001:db8::/64"],
    ["2001:db8::5/64", "2001:db8::/64"],
    ["2001:0DB8:0:0:1:0:0:1", "2001:db8::1:0:0:1/128"],
    ["2001:db8:0:1:1:1:1:1", "2001:db8:0:1:1:1:1:1/128"],
    ["::ffff:10.13.17.11", "::ffff:10.13.17.11/128"],
    ["::ffff:0a0d:110b/128", "::ffff:10.13.17.11/128"],
    ["::ffff:10.13.17.11/96", "::ffff:0.0.0.0/96"],
    ["::/0", "::/0"],
    ["::1", "::1/128"],
    ["not-a-cidr", "not-a-cidr"],
  ]) {
    sandbox.rawCidr = rawCidr;
    assert.equal(
      vm.runInContext("canonicalizePodFirewallCIDRForDiff(rawCidr)", sandbox),
      wantCanon,
      "canonicalize CIDR mismatch for " + rawCidr
    );
  }

  // 2. Non-owner gating (omits firewall controls and never sends egress_policy on savePod):
  podObj.member_role = "editor";
  const editorHTML = vm.runInContext("renderPodFirewallSection(state.pods[0])", sandbox);
  assert.ok(editorHTML.includes('data-non-owner-firewall="1"'));
  assert.ok(!editorHTML.includes("pod-firewall-mode-select"));
  assert.ok(!editorHTML.includes("pod-apply-firewall"));
  assert.ok(!editorHTML.includes("Apply Firewall"));

  podForm.fwControlsPresent = false;
  apiCalls = [];
  modalClosed = false;
  nextApiImpl = async () => ({ ...podObj });
  await vm.runInContext("savePod(podForm)", sandbox);
  assert.equal(apiCalls.length, 1);
  assert.equal(apiCalls[0].url, "/api/pods/pod-1");
  assert.equal("egress_policy" in apiCalls[0].opts.body, false, "non-owner savePod must never send egress_policy");
  assert.equal(modalClosed, true);

  // Even if stale controls remained in DOM, non-owner guard still omits egress_policy:
  podForm.fwControlsPresent = true;
  modeSel.value = "offline";
  apiCalls = [];
  nextApiImpl = async () => ({ ...podObj });
  await vm.runInContext("savePod(podForm)", sandbox);
  assert.equal(apiCalls.length, 1);
  assert.equal("egress_policy" in apiCalls[0].opts.body, false, "non-owner guard must never send egress_policy");
  modeSel.value = "standard";

  // 3. Locked encrypted Pod gating (omits firewall controls and never sends egress_policy on savePod):
  podObj.member_role = "owner";
  podObj.locked = true;
  const lockedHTML = vm.runInContext("renderPodFirewallSection(state.pods[0])", sandbox);
  assert.ok(lockedHTML.includes('data-locked-firewall="1"'));
  assert.ok(!lockedHTML.includes("pod-firewall-mode-select"));
  assert.ok(!lockedHTML.includes("pod-apply-firewall"));
  assert.ok(!lockedHTML.includes("Apply Firewall"));

  podForm.fwControlsPresent = false;
  apiCalls = [];
  modalClosed = false;
  await vm.runInContext("savePod(podForm)", sandbox);
  assert.equal(apiCalls.length, 1);
  assert.equal("egress_policy" in apiCalls[0].opts.body, false, "locked Pod savePod must never send egress_policy");
  assert.equal(modalClosed, true);

  // Even if Pod auto-locked while modal was open (fwControlsPresent=true), locked guard omits egress_policy:
  podForm.fwControlsPresent = true;
  modeSel.value = "offline";
  apiCalls = [];
  nextApiImpl = async () => ({ ...podObj });
  await vm.runInContext("savePod(podForm)", sandbox);
  assert.equal(apiCalls.length, 1);
  assert.equal("egress_policy" in apiCalls[0].opts.body, false, "auto-locked Pod must never send egress_policy");
  modeSel.value = "standard";

  // 4. Unlocked owner render: zero Apply Firewall button & zero-XSS escaping:
  podObj.locked = false;
  podObj.egress_policy = {
    mode: "standard",
    allow_rules: [{ cidr: "10.13.17.11/32", protocol: "tcp", port: 3000, comment: '<img src=x onerror="alert(1)">' }],
  };
  const ownerHTML = vm.runInContext("renderPodFirewallSection(state.pods[0])", sandbox);
  assert.ok(ownerHTML.includes('id="pod-firewall-mode-select"'));
  assert.ok(ownerHTML.includes('id="pod-firewall-error"'));
  assert.ok(!ownerHTML.includes("pod-apply-firewall-btn"), "duplicate Apply Firewall button must not render");
  assert.ok(!ownerHTML.includes("pod-firewall-actions"), "pod-firewall-actions footer must not render");
  assert.ok(!ownerHTML.includes("Apply Firewall"), "Apply Firewall label must not render");
  assert.ok(!ownerHTML.includes('<img src=x'), "raw HTML tag must be escaped");
  assert.ok(ownerHTML.includes("&lt;img src=x onerror=&quot;alert(1)&quot;&gt;"));

  const newPodHTML = vm.runInContext("renderPodFirewallSection({}, { isNew: true })", sandbox);
  assert.ok(newPodHTML.includes('data-new-pod-firewall="1"'));
  assert.ok(!newPodHTML.includes("pod-apply-firewall-btn"));
  assert.ok(!newPodHTML.includes("Apply Firewall"));

  // 5. Saving unchanged firewall rules omits body.egress_policy (non-clobbering!):
  podObj.egress_policy = {
    mode: "standard",
    allow_rules: [{ cidr: "10.13.17.11/32", protocol: "tcp", port: 3000, comment: "Forgejo" }],
  };
  modeSel.value = "standard";
  dnsCb.checked = true;
  vm.runInContext('replacePodFirewallRuleListDOM(modalRoot, "allow", state.pods[0].egress_policy.allow_rules)', sandbox);
  vm.runInContext('replacePodFirewallRuleListDOM(modalRoot, "deny", [])', sandbox);
  vm.runInContext("wirePodFirewallControls(modalRoot, state.pods[0])", sandbox);

  podForm._values.display_name = "Studio Renamed";
  apiCalls = [];
  toasts = [];
  modalClosed = false;
  podsRefreshed = 0;
  nextApiImpl = async (url, opts) => ({
    ...podObj,
    display_name: opts.body.display_name,
  });
  await vm.runInContext("savePod(podForm)", sandbox);
  assert.equal(apiCalls.length, 1);
  assert.equal(apiCalls[0].url, "/api/pods/pod-1");
  assert.equal(apiCalls[0].opts.method, "PUT");
  assert.equal("egress_policy" in apiCalls[0].opts.body, false, "unchanged firewall policy must be omitted from PUT /api/pods/{id}");
  assert.equal(modalClosed, true);
  assert.equal(podsRefreshed, 1);
  assert.equal(toasts[toasts.length - 1].msg, "Pod updated");

  // 6. Mode switching, Allow DNS toggle, protocol->port disabling, row add/remove, and unified savePod PUT:
  allowList.rows = [];
  denyList.rows = [];
  modeSel.changeTo("strict");
  assert.equal(dnsWrap.hidden, false, "Allow DNS must appear in Strict mode");
  assert.equal(rulesWrap.hidden, false, "Rules must stay visible in Strict mode");

  modeSel.changeTo("offline");
  assert.equal(dnsWrap.hidden, true, "Allow DNS must hide in Offline mode");
  assert.equal(rulesWrap.hidden, true, "Allow/Deny rules must hide in Offline mode");

  modeSel.changeTo("strict");
  dnsCb.checked = false;

  const allowRow = vm.runInContext('addPodFirewallRuleRow("allow", modalRoot)', sandbox);
  assert.equal(allowEmpty.hidden, true);
  allowRow.cidrEl.typeIn("10.13.17.11");
  allowRow.protoEl.changeTo("tcp");
  allowRow.portEl.typeIn("3000");
  allowRow.commentEl.typeIn("Forgejo");

  // Switching protocol to icmp disables and clears port input:
  const denyRow = vm.runInContext('addPodFirewallRuleRow("deny", modalRoot)', sandbox);
  denyRow.protoEl.changeTo("tcp");
  denyRow.portEl.typeIn("25");
  denyRow.protoEl.changeTo("icmp");
  assert.equal(denyRow.portEl.disabled, true);
  assert.equal(denyRow.portEl.value, "");

  // Remove denyRow and add a port-only TCP 25 deny rule:
  vm.runInContext("removePodFirewallRuleRow(modalRoot.querySelector('#pod-fw-deny-list').rows[0].removeBtn, modalRoot)", sandbox);
  assert.equal(denyEmpty.hidden, false);
  const smtpDeny = vm.runInContext('addPodFirewallRuleRow("deny", modalRoot)', sandbox);
  smtpDeny.cidrEl.value = "";
  smtpDeny.protoEl.changeTo("tcp");
  smtpDeny.portEl.typeIn("25");
  smtpDeny.commentEl.typeIn("Block SMTP");

  const canonicalSavedPolicy = {
    mode: "strict",
    allow_dns: false,
    allow_rules: [{ cidr: "10.13.17.11/32", protocol: "tcp", port: 3000, comment: "Forgejo" }],
    deny_rules: [{ protocol: "tcp", port: 25, comment: "Block SMTP" }],
  };
  nextApiImpl = async () => ({
    ...podObj,
    egress_policy: canonicalSavedPolicy,
  });

  apiCalls = [];
  toasts = [];
  modalClosed = false;
  podsRefreshed = 0;
  await vm.runInContext("savePod(podForm)", sandbox);
  assert.equal(apiCalls.length, 1);
  assert.equal(apiCalls[0].url, "/api/pods/pod-1");
  assert.equal(apiCalls[0].opts.method, "PUT");
  assert.deepEqual(JSON.parse(JSON.stringify(apiCalls[0].opts.body.egress_policy)), {
    mode: "strict",
    allow_dns: false,
    allow_rules: [{ cidr: "10.13.17.11", protocol: "tcp", port: 3000, comment: "Forgejo" }],
    deny_rules: [{ protocol: "tcp", port: 25, comment: "Block SMTP" }],
  });
  assert.deepEqual(JSON.parse(JSON.stringify(podObj.egress_policy)), canonicalSavedPolicy);
  assert.equal(modalClosed, true);
  assert.equal(podsRefreshed, 1);
  assert.equal(toasts[toasts.length - 1].msg, "Pod & firewall settings updated");

  // Re-opening Pod Settings with canonicalized 10.13.17.11/32 (or even with bare 10.13.17.11) and saving unchanged omits egress_policy:
  apiCalls = [];
  toasts = [];
  await vm.runInContext("savePod(podForm)", sandbox);
  assert.equal(apiCalls.length, 1);
  assert.equal("egress_policy" in apiCalls[0].opts.body, false, "canonical CIDR equivalence must prevent false egress_policy diff");
  assert.equal(toasts[toasts.length - 1].msg, "Pod updated");

  vm.runInContext('replacePodFirewallRuleListDOM(modalRoot, "allow", state.pods[0].egress_policy.allow_rules)', sandbox);
  vm.runInContext('replacePodFirewallRuleListDOM(modalRoot, "deny", state.pods[0].egress_policy.deny_rules)', sandbox);

  // 7. Invalid firewall rule on Save Settings from General tab:
  //    displays #pod-firewall-error, switches to Runtime tab, does NOT call PUT /api/pods/{id}, and keeps modal open!
  vm.runInContext("switchTab(generalTab)", sandbox);
  assert.equal(generalTab.active, true);
  assert.equal(runtimeTab.active, false);
  assert.equal(runtimePane.hidden, true);

  const partialAllow = vm.runInContext('addPodFirewallRuleRow("allow", modalRoot)', sandbox);
  assert.equal(partialAllow.dataset.fwUntouched, "1");
  partialAllow.portEl.typeIn("5432");
  assert.equal(partialAllow.dataset.fwUntouched, undefined, "typing into port clears fwUntouched");

  apiCalls = [];
  toasts = [];
  modalClosed = false;
  podsRefreshed = 0;
  const snapshotBeforeInvalid = JSON.stringify(podObj.egress_policy);
  await vm.runInContext("savePod(podForm)", sandbox);
  assert.equal(apiCalls.length, 0, "invalid firewall rule must not call PUT /api/pods/{id}");
  assert.equal(modalClosed, false, "modal must stay open on validation error");
  assert.equal(podsRefreshed, 0);
  assert.equal(errEl.hidden, false, "#pod-firewall-error must be shown");
  assert.ok(errEl.textContent.includes("CIDR or IP is required"), "unexpected error: " + errEl.textContent);
  assert.equal(runtimeTab.active, true, "must switch to Runtime tab so error is visible");
  assert.equal(generalTab.active, false);
  assert.equal(runtimePane.hidden, false, "Runtime pane must be unhidden");
  assert.equal(generalPane.hidden, true);
  assert.equal(JSON.stringify(podObj.egress_policy), snapshotBeforeInvalid, "Pod must not be mutated on validation error");

  // 8. Blank Allow row and untouched blank Deny row are skipped; allow_dns toggle sends updated policy;
  //    and server failure keeps modal open and shows error in #pod-firewall-error on Runtime tab:
  partialAllow.portEl.typeIn("");
  const untouchedDeny = vm.runInContext('addPodFirewallRuleRow("deny", modalRoot)', sandbox);
  assert.equal(untouchedDeny.dataset.fwUntouched, "1");
  dnsCb.checked = true;

  // First verify backend PUT failure keeps modal open, populates #pod-firewall-error, sets fwApplyPending="1",
  // disables submitBtn with "Saving…" while in flight (blocking concurrent savePod calls!), and restores submitBtn in finally:
  vm.runInContext("switchTab(generalTab)", sandbox);
  apiCalls = [];
  modalClosed = false;
  let rejectInFlightPut;
  nextApiImpl = () =>
    new Promise((_, reject) => {
      rejectInFlightPut = reject;
    });
  const firstSavePromise = vm.runInContext("savePod(podForm)", sandbox);
  assert.equal(podForm._podSaving, true, "form._podSaving must be true while PUT is in flight");
  assert.equal(submitBtn.disabled, true, "submit button must be disabled while PUT is in flight");
  assert.equal(submitBtn.textContent, "Saving…", "submit button must show Saving… while in flight");

  // Concurrent double-submit while first PUT is in flight must return early without firing a 2nd API call:
  await vm.runInContext("savePod(podForm)", sandbox);
  assert.equal(apiCalls.length, 1, "concurrent savePod call must be blocked while in flight");

  rejectInFlightPut(new Error("nftables reload failed"));
  await firstSavePromise;
  assert.equal(podForm._podSaving, false, "form._podSaving must reset in finally");
  assert.equal(submitBtn.disabled, false, "submit button must re-enable after PUT failure");
  assert.equal(submitBtn.textContent, "Save Changes", "submit button label must restore after PUT failure");
  assert.equal(podForm.dataset.fwApplyPending, "1", "failed firewall PUT must latch fwApplyPending=1");
  assert.equal(modalClosed, false, "modal must remain open when PUT /api/pods/{id} fails");
  assert.equal(errEl.hidden, false);
  assert.equal(errEl.textContent, "nftables reload failed");
  assert.equal(runtimeTab.active, true, "must switch to Runtime tab on firewall PUT error");
  assert.equal(runtimePane.hidden, false);

  // Even if state.pods refreshed to match the draft before retry, fwApplyPending="1" forces body.egress_policy to be sent on retry
  // and clears fwApplyPending once PUT /api/pods/{id} succeeds:
  const prevStoredPolicy = podObj.egress_policy;
  podObj.egress_policy = JSON.parse(JSON.stringify(apiCalls[0].opts.body.egress_policy));
  apiCalls = [];
  toasts = [];
  modalClosed = false;
  nextApiImpl = async (url, opts) => ({
    ...podObj,
    egress_policy: opts.body.egress_policy,
  });
  await vm.runInContext("savePod(podForm)", sandbox);
  assert.equal(errEl.hidden, true, "successful save clears #pod-firewall-error");
  assert.equal(podForm.dataset.fwApplyPending, undefined, "successful save clears fwApplyPending");
  assert.equal(submitBtn.disabled, false);
  assert.equal(submitBtn.textContent, "Save Changes");
  assert.equal(modalClosed, true);
  assert.equal(apiCalls.length, 1);
  assert.equal("egress_policy" in apiCalls[0].opts.body, true, "fwApplyPending=1 must force retry of egress_policy");
  assert.equal(apiCalls[0].opts.body.egress_policy.allow_dns, true);
  assert.equal(apiCalls[0].opts.body.egress_policy.allow_rules.length, 1, "blank allow row must be skipped");
  assert.equal(apiCalls[0].opts.body.egress_policy.deny_rules.length, 1, "untouched blank deny row must be skipped");
  assert.equal(toasts[toasts.length - 1].msg, "Pod & firewall settings updated");
  void prevStoredPolicy;

  // 9. Comment-less protocol-only Deny Rule & typed-then-cleared blank Deny Rule:
  //    a0) Clicking + Add Deny Rule, typing into Port (clearing fwUntouched), and clearing Port back to ""
  //        WITHOUT changing .pod-fw-proto keeps fwDefaultProto="1" and skips the visually blank row
  //        (never saving an accidental blanket { protocol: "tcp" } deny-all-TCP rule!):
  vm.runInContext('replacePodFirewallRuleListDOM(modalRoot, "allow", state.pods[0].egress_policy.allow_rules)', sandbox);
  vm.runInContext('replacePodFirewallRuleListDOM(modalRoot, "deny", state.pods[0].egress_policy.deny_rules)', sandbox);
  const typedClearedDeny = vm.runInContext('addPodFirewallRuleRow("deny", modalRoot)', sandbox);
  assert.equal(typedClearedDeny.dataset.fwUntouched, "1");
  assert.equal(typedClearedDeny.dataset.fwDefaultProto, "1");
  typedClearedDeny.portEl.typeIn("25");
  assert.equal(typedClearedDeny.dataset.fwUntouched, undefined, "typing into port clears fwUntouched");
  assert.equal(typedClearedDeny.dataset.fwDefaultProto, "1", "typing into port must preserve fwDefaultProto");
  typedClearedDeny.portEl.typeIn("");

  apiCalls = [];
  nextApiImpl = async () => ({ ...podObj });
  await vm.runInContext("savePod(podForm)", sandbox);
  assert.equal(apiCalls.length, 1);
  assert.equal("egress_policy" in apiCalls[0].opts.body, false, "typed-then-cleared blank deny row with default proto must be skipped");

  //    a) Creating via + Add Deny Rule -> changing protocol to "icmp" clears BOTH fwUntouched and fwDefaultProto
  //       and saves { protocol: "icmp" }, while an untouched sibling + Add Deny Rule row is still skipped!
  vm.runInContext('replacePodFirewallRuleListDOM(modalRoot, "allow", state.pods[0].egress_policy.allow_rules)', sandbox);
  vm.runInContext('replacePodFirewallRuleListDOM(modalRoot, "deny", state.pods[0].egress_policy.deny_rules)', sandbox);
  const icmpDeny = vm.runInContext('addPodFirewallRuleRow("deny", modalRoot)', sandbox);
  assert.equal(icmpDeny.dataset.fwUntouched, "1");
  assert.equal(icmpDeny.dataset.fwDefaultProto, "1");
  icmpDeny.protoEl.changeTo("icmp");
  assert.equal(icmpDeny.dataset.fwUntouched, undefined, "selecting protocol clears fwUntouched");
  assert.equal(icmpDeny.dataset.fwDefaultProto, undefined, "selecting protocol clears fwDefaultProto");
  assert.equal(icmpDeny.portEl.disabled, true);
  const extraUntouchedDeny = vm.runInContext('addPodFirewallRuleRow("deny", modalRoot)', sandbox);
  assert.equal(extraUntouchedDeny.dataset.fwUntouched, "1");

  apiCalls = [];
  nextApiImpl = async (url, opts) => ({
    ...podObj,
    egress_policy: opts.body.egress_policy,
  });
  await vm.runInContext("savePod(podForm)", sandbox);
  assert.equal(errEl.hidden, true);
  assert.equal(apiCalls.length, 1);
  assert.deepEqual(JSON.parse(JSON.stringify(apiCalls[0].opts.body.egress_policy.deny_rules)), [
    { protocol: "tcp", port: 25, comment: "Block SMTP" },
    { protocol: "icmp" },
  ]);

  //    b) Re-rendering persisted comment-less { protocol: "icmp" } and saving:
  //       1) Unchanged save omits body.egress_policy (not falsely treating icmp row as blank!).
  vm.runInContext('replacePodFirewallRuleListDOM(modalRoot, "allow", state.pods[0].egress_policy.allow_rules)', sandbox);
  vm.runInContext('replacePodFirewallRuleListDOM(modalRoot, "deny", state.pods[0].egress_policy.deny_rules)', sandbox);
  assert.equal(denyList.rows[1].dataset.fwUntouched, undefined, "rendered saved deny row must not have fwUntouched");
  apiCalls = [];
  nextApiImpl = async () => ({ ...podObj });
  await vm.runInContext("savePod(podForm)", sandbox);
  assert.equal(apiCalls.length, 1);
  assert.equal("egress_policy" in apiCalls[0].opts.body, false, "unchanged comment-less icmp deny rule must not trigger false diff");

  //       2) Toggling Allow DNS without touching the icmp row preserves { protocol: "icmp" }!
  dnsCb.checked = false;
  apiCalls = [];
  nextApiImpl = async (url, opts) => ({
    ...podObj,
    egress_policy: opts.body.egress_policy,
  });
  await vm.runInContext("savePod(podForm)", sandbox);
  assert.equal(apiCalls.length, 1);
  assert.equal(apiCalls[0].opts.body.egress_policy.allow_dns, false);
  assert.deepEqual(JSON.parse(JSON.stringify(apiCalls[0].opts.body.egress_policy.deny_rules)), [
    { protocol: "tcp", port: 25, comment: "Block SMTP" },
    { protocol: "icmp" },
  ]);

  // 10. Offline mode ignores hidden blank/incomplete rule rows on transition, and omits egress_policy when already Offline:
  vm.runInContext('addPodFirewallRuleRow("allow", modalRoot)', sandbox);
  const hiddenPartial = vm.runInContext('addPodFirewallRuleRow("allow", modalRoot)', sandbox);
  hiddenPartial.portEl.typeIn("9090");
  modeSel.changeTo("offline");
  assert.equal(rulesWrap.hidden, true);

  apiCalls = [];
  toasts = [];
  nextApiImpl = async () => ({
    ...podObj,
    egress_policy: { mode: "offline" },
  });
  await vm.runInContext("savePod(podForm)", sandbox);
  assert.equal(errEl.hidden, true);
  assert.equal(apiCalls.length, 1);
  assert.deepEqual(JSON.parse(JSON.stringify(apiCalls[0].opts.body.egress_policy)), {
    mode: "offline",
    allow_rules: [],
    deny_rules: [],
  });
  assert.equal(toasts[toasts.length - 1].msg, "Pod & firewall settings updated");

  // Re-saving while already Offline (even if existing.egress_policy had stored rules) omits egress_policy:
  podObj.egress_policy = {
    mode: "offline",
    allow_rules: [{ cidr: "10.13.17.11/32", protocol: "tcp", port: 3000 }],
  };
  apiCalls = [];
  toasts = [];
  await vm.runInContext("savePod(podForm)", sandbox);
  assert.equal(apiCalls.length, 1);
  assert.equal("egress_policy" in apiCalls[0].opts.body, false, "unchanged Offline mode must omit egress_policy");
  assert.equal(toasts[toasts.length - 1].msg, "Pod updated");

  // 11. Non-restore POST /api/pods create branch also guards double-submit and toggles "Creating…" -> "Create Pod":
  const createBtn = { disabled: false, textContent: "Create Pod" };
  activeExternalSubmitBtn = createBtn;
  sandbox.createPodForm = {
    id: "pod-settings-form",
    dataset: { podId: "", form: "pod" },
    _values: { display_name: "New Pod", slug: "new-pod", sandbox_image: "ratchet-sandbox:latest", idle_reap_seconds: "120" },
    closest(sel) { return sel === ".modal" ? modalEl : null; },
    querySelector(sel) {
      if (sel === 'button[type="submit"]') return null;
      if (sel === '[name="allow_privileged"]') return { checked: false };
      return null;
    },
  };
  apiCalls = [];
  let resolveCreate;
  nextApiImpl = () =>
    new Promise((resolve) => {
      resolveCreate = resolve;
    });
  const createPromise = vm.runInContext("savePod(createPodForm)", sandbox);
  assert.equal(sandbox.createPodForm._podSaving, true);
  assert.equal(createBtn.disabled, true);
  assert.equal(createBtn.textContent, "Creating…");
  await vm.runInContext("savePod(createPodForm)", sandbox);
  assert.equal(apiCalls.length, 1, "concurrent POST /api/pods must be blocked while in flight");
  assert.equal(apiCalls[0].url, "/api/pods");
  resolveCreate({ id: "pod-new" });
  await createPromise;
  assert.equal(sandbox.createPodForm._podSaving, false);
  assert.equal(createBtn.disabled, false);
  assert.equal(createBtn.textContent, "Create Pod");

  // 12. collectPod(form) never includes egress_policy on its own:
  const collected = JSON.parse(JSON.stringify(vm.runInContext("collectPod(podForm)", sandbox)));
  assert.equal("egress_policy" in collected, false, "collectPod must never overwrite egress_policy");
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`

	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(
		os.Environ(),
		"SWITCH_TAB="+switchTabJS,
		"FW_SECTION="+fwSection,
		"COLLECT_POD="+collectPodJS,
		"SAVE_POD="+savePodJS,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Pod Firewall UI VM test failed: %v\n%s", err, string(out))
	}
}

func TestPinnedModalFootersLayoutAndModals(t *testing.T) {
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for pinned modal footers UI VM test")
	}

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
	extractCSSRuleBody := func(selector string) string {
		t.Helper()
		idx := strings.Index(css, selector+" {")
		if idx < 0 {
			idx = strings.Index(css, selector+"{")
		}
		if idx < 0 {
			t.Fatalf("styles.css missing CSS rule %q", selector)
		}
		openBrace := strings.Index(css[idx:], "{")
		closeBrace := strings.Index(css[idx+openBrace:], "}")
		if openBrace < 0 || closeBrace < 0 {
			t.Fatalf("styles.css malformed CSS rule %q", selector)
		}
		return css[idx+openBrace+1 : idx+openBrace+closeBrace]
	}

	modalRule := extractCSSRuleBody("\n.modal")
	for _, prop := range []string{
		"display: flex;",
		"flex-direction: column;",
		"overflow: hidden;",
		"max-height: calc(100vh - 80px);",
		"max-height: calc(100dvh - 80px);",
	} {
		if !strings.Contains(modalRule, prop) {
			t.Fatalf(".modal rule missing %q:\n%s", prop, modalRule)
		}
	}

	modalHeadRule := extractCSSRuleBody("\n.modal-head")
	if !strings.Contains(modalHeadRule, "flex: 0 0 auto;") {
		t.Fatalf(".modal-head rule missing flex: 0 0 auto;:\n%s", modalHeadRule)
	}

	modalBodyRule := extractCSSRuleBody("\n.modal-body")
	for _, prop := range []string{
		"flex: 1 1 auto;",
		"min-height: 0;",
		"overflow-y: auto;",
		"overscroll-behavior: contain;",
	} {
		if !strings.Contains(modalBodyRule, prop) {
			t.Fatalf(".modal-body rule missing %q:\n%s", prop, modalBodyRule)
		}
	}

	modalFootRule := extractCSSRuleBody("\n.modal-foot")
	for _, prop := range []string{
		"flex: 0 0 auto;",
		"padding: 12px 18px;",
		"border-top: 1px solid var(--border);",
		"display: flex;",
		"justify-content: flex-end;",
		"align-items: center;",
		"gap: 8px;",
		"flex-wrap: wrap;",
		"background: var(--bg-1);",
	} {
		if !strings.Contains(modalFootRule, prop) {
			t.Fatalf(".modal-foot rule missing %q:\n%s", prop, modalFootRule)
		}
	}

	modalFootHiddenRule := extractCSSRuleBody("\n.modal-foot[hidden]")
	if !strings.Contains(modalFootHiddenRule, "display: none;") {
		t.Fatalf(".modal-foot[hidden] rule missing display: none;:\n%s", modalFootHiddenRule)
	}

	drawStageRule := extractCSSRuleBody("\n.draw-stage")
	for _, prop := range []string{
		"flex: 1 1 auto;",
		"min-height: 0;",
		"overflow: auto;",
		"align-items: flex-start;",
	} {
		if !strings.Contains(drawStageRule, prop) {
			t.Fatalf(".draw-stage rule missing %q:\n%s", prop, drawStageRule)
		}
	}

	for _, mobileProp := range []string{
		".modal-backdrop,\n  .draw-backdrop {\n    padding: 12px;\n  }",
		"max-height: calc(100vh - 24px);",
		"max-height: calc(100dvh - 24px);",
	} {
		if !strings.Contains(css, mobileProp) {
			t.Fatalf("styles.css missing mobile responsive modal rule %q", mobileProp)
		}
	}

	for _, deadRule := range []string{".pod-form-footer", ".tts-pron-footer"} {
		if strings.Contains(css, deadRule) {
			t.Fatalf("styles.css still contains dead rule %q", deadRule)
		}
	}

	appJS := getAsset("/app.js")
	for _, deadToken := range []string{`class="pod-form-footer`, "tts-pron-footer"} {
		if strings.Contains(appJS, deadToken) {
			t.Fatalf("app.js still contains dead footer class %q", deadToken)
		}
	}

	sliceSection := func(startMarker, endMarker string) string {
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

	taskModalsJS := sliceSection("function openEditTaskModal(task)", "async function taskReopenAction(taskId)")
	speechModalJS := sliceSection("function openSpeechHistoryModal(botId)", "function auditionSpeechFromEl(el)")
	modalInfraJS := sliceSection("function formatModalFooterAttrs(attrs)", "async function loadPodVMPane(podId, root)")
	podTopModalJS := sliceSection("function openPodTopModal(podId)", "function wirePodTopControls(podId, root)")
	botModalJS := sliceSection("function openBotModal(existing, podId, opts = {})", "function openGlobalSkills()")
	unlockPodJS := sliceSection("function renderUnlockPodBody(pod)", "function resetUnlockedWorkspaceState(podId)")
	unlockSubmitJS := sliceSection("async function submitUnlockPodRecovery(form)", "async function lockPod(podId)")
	collectPodJS := sliceSection("function collectPod(form)", "function collectBot(form)")
	savePodAndBotJS := sliceSection("async function savePod(form)", "async function createWebhook(form)")
	accountAndAdminJS := sliceSection("async function openAccountImageSettingsModal()", "const QR_GF_EXP =")
	notificationsJS := sliceSection("async function openNotificationsModal()", "async function sendTestPush(deviceId)")
	ttsPronJS := sliceSection("const DEFAULT_TTS_PRONUNCIATIONS =", "async function handleFormSubmit(form)")
	logsModalJS := sliceSection("async function openLogsModal()", "async function clearLogs()")
	destroyTmuxJS := sliceSection("function openDestroyPodTerminalModal(pod)", "async function stopPodTerminal(pod)")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

// Lightweight HTML tree + selector DOM so real template strings from app.js
// parse into actual parent/child elements (.modal > .modal-head, .modal-body, .modal-foot).
const VOID_TAGS = new Set(["area", "base", "br", "col", "embed", "hr", "img", "input", "link", "meta", "param", "source", "track", "wbr"]);

function decodeEntities(s) {
  return String(s ?? "")
    .replace(/&#10;/g, "\n")
    .replace(/&quot;/g, '"')
    .replace(/&#39;/g, "'")
    .replace(/&lt;/g, "<")
    .replace(/&gt;/g, ">")
    .replace(/&amp;/g, "&");
}

function toCamelDataKey(attrName) {
  return attrName
    .slice(5)
    .replace(/-([a-z0-9])/g, (_, ch) => ch.toUpperCase());
}

function toKebabDataAttr(prop) {
  return "data-" + String(prop).replace(/[A-Z]/g, (m) => "-" + m.toLowerCase());
}

class MiniElement {
  constructor(tagName = "DIV") {
    this.tagName = String(tagName || "DIV").toUpperCase();
    this.parentNode = null;
    this.childNodes = [];
    this._attrs = new Map();
    this._listeners = new Map();
    this.style = {};
    this._value = undefined;
    this._checked = undefined;
    this.disabled = false;
    this.readOnly = false;
    const self = this;
    this.dataset = new Proxy({}, {
      get(_, prop) {
        if (typeof prop !== "string") return undefined;
        const k = toKebabDataAttr(prop);
        return self._attrs.has(k) ? self._attrs.get(k) : undefined;
      },
      set(_, prop, val) {
        const k = toKebabDataAttr(prop);
        self._attrs.set(k, String(val));
        return true;
      },
      deleteProperty(_, prop) {
        const k = toKebabDataAttr(prop);
        self._attrs.delete(k);
        return true;
      },
    });
    this.classList = {
      _set() {
        return new Set(String(self._attrs.get("class") || "").split(/\s+/).filter(Boolean));
      },
      contains(cls) {
        return this._set().has(cls);
      },
      add(...classes) {
        const s = this._set();
        for (const c of classes) if (c) s.add(c);
        self._attrs.set("class", [...s].join(" "));
      },
      remove(...classes) {
        const s = this._set();
        for (const c of classes) s.delete(c);
        self._attrs.set("class", [...s].join(" "));
      },
      toggle(cls, force) {
        const s = this._set();
        const on = force !== undefined ? Boolean(force) : !s.has(cls);
        if (on) s.add(cls);
        else s.delete(cls);
        self._attrs.set("class", [...s].join(" "));
        return on;
      },
    };
  }

  get isConnected() {
    let cur = this;
    while (cur) {
      if (cur === docRoot) return true;
      cur = cur.parentNode;
    }
    return false;
  }
  get parentElement() { return this.parentNode; }
  get children() { return this.childNodes.filter((c) => c instanceof MiniElement); }
  get childElementCount() { return this.children.length; }
  get firstElementChild() { return this.children[0] || null; }

  get id() { return this._attrs.get("id") || ""; }
  set id(v) { if (v) this._attrs.set("id", String(v)); else this._attrs.delete("id"); }

  get name() { return this._attrs.get("name") || ""; }
  set name(v) { if (v) this._attrs.set("name", String(v)); else this._attrs.delete("name"); }

  get type() {
    if (this._attrs.has("type")) return this._attrs.get("type");
    if (this.tagName === "BUTTON") return "submit";
    return "";
  }
  set type(v) { this._attrs.set("type", String(v)); }

  get className() { return this._attrs.get("class") || ""; }
  set className(v) { this._attrs.set("class", String(v ?? "")); }

  get hidden() { return this._attrs.has("hidden"); }
  set hidden(v) { if (v) this._attrs.set("hidden", ""); else this._attrs.delete("hidden"); }

  get placeholder() { return this._attrs.get("placeholder") || ""; }
  set placeholder(v) { this._attrs.set("placeholder", String(v ?? "")); }

  get value() {
    if (this._value !== undefined) return this._value;
    if (this.tagName === "TEXTAREA") return this.textContent;
    if (this.tagName === "SELECT") {
      const opts = this.querySelectorAll("option");
      const sel = opts.find((o) => o._attrs.has("selected")) || opts[0];
      return sel ? sel.value : "";
    }
    return this._attrs.get("value") || "";
  }
  set value(v) { this._value = String(v ?? ""); }

  get checked() {
    if (this._checked !== undefined) return this._checked;
    return this._attrs.has("checked");
  }
  set checked(v) { this._checked = Boolean(v); }

  get textContent() {
    let out = "";
    for (const c of this.childNodes) {
      out += typeof c === "string" ? c : c.textContent;
    }
    return out;
  }
  set textContent(v) {
    this.childNodes = v === "" || v === null || v === undefined ? [] : [String(v)];
  }

  get innerHTML() {
    return this._rawHTML || this.textContent;
  }
  set innerHTML(html) {
    this._rawHTML = String(html ?? "");
    for (const old of this.childNodes) {
      if (old instanceof MiniElement) old.parentNode = null;
    }
    this.childNodes = [];
    for (const child of parseHTMLFragment(this._rawHTML)) {
      this.appendChild(child);
    }
  }

  setAttribute(k, v) {
    const key = String(k).toLowerCase();
    this._attrs.set(key, String(v ?? ""));
    if (key === "disabled") this.disabled = true;
  }
  getAttribute(k) {
    const key = String(k).toLowerCase();
    return this._attrs.has(key) ? this._attrs.get(key) : null;
  }
  hasAttribute(k) {
    return this._attrs.has(String(k).toLowerCase());
  }
  removeAttribute(k) {
    const key = String(k).toLowerCase();
    this._attrs.delete(key);
    if (key === "disabled") this.disabled = false;
  }

  appendChild(node) {
    if (node instanceof MiniElement) {
      if (node.parentNode) node.remove();
      node.parentNode = this;
    }
    this.childNodes.push(node);
    return node;
  }
  removeChild(node) {
    const idx = this.childNodes.indexOf(node);
    if (idx >= 0) {
      this.childNodes.splice(idx, 1);
      if (node instanceof MiniElement) node.parentNode = null;
    }
    return node;
  }
  remove() {
    if (this.parentNode) this.parentNode.removeChild(this);
  }

  focus() {}
  select() {}

  addEventListener(type, fn) {
    if (!this._listeners.has(type)) this._listeners.set(type, []);
    this._listeners.get(type).push(fn);
  }
  dispatchEvent(ev) {
    const list = this._listeners.get(ev.type) || [];
    for (const fn of list) fn(ev);
  }

  matches(selector) {
    return selector.split(",").some((part) => matchesCompound(this, part.trim()));
  }
  closest(selector) {
    let cur = this;
    while (cur && cur instanceof MiniElement) {
      if (cur.matches(selector)) return cur;
      cur = cur.parentNode;
    }
    return null;
  }
  querySelector(selector) {
    return this.querySelectorAll(selector)[0] || null;
  }
  querySelectorAll(selector) {
    const groups = selector.split(",").map((s) => s.trim()).filter(Boolean);
    const out = [];
    const visit = (el) => {
      for (const ch of el.children) {
        if (groups.some((g) => matchesDescendantSelector(ch, g, this))) {
          out.push(ch);
        }
        visit(ch);
      }
    };
    visit(this);
    return out;
  }
}

function matchesSimple(el, simple) {
  if (!simple) return true;
  let rem = simple;
  const tagMatch = /^[a-zA-Z0-9-]+/.exec(rem);
  if (tagMatch) {
    if (el.tagName !== tagMatch[0].toUpperCase()) return false;
    rem = rem.slice(tagMatch[0].length);
  }
  while (rem.length > 0) {
    if (rem[0] === "#") {
      const m = /^#([a-zA-Z0-9_-]+)/.exec(rem);
      if (!m || el.id !== m[1]) return false;
      rem = rem.slice(m[0].length);
    } else if (rem[0] === ".") {
      const m = /^\.([a-zA-Z0-9_-]+)/.exec(rem);
      if (!m || !el.classList.contains(m[1])) return false;
      rem = rem.slice(m[0].length);
    } else if (rem[0] === "[") {
      const m = /^\[([a-zA-Z0-9_:-]+)(?:="((?:\\.|[^"\\])*)")?\]/.exec(rem);
      if (!m) return false;
      const attrName = m[1].toLowerCase();
      if (m[2] === undefined) {
        if (!el.hasAttribute(attrName)) return false;
      } else {
        const want = m[2].replace(/\\"/g, '"').replace(/\\\\/g, "\\");
        if (el.getAttribute(attrName) !== want) return false;
      }
      rem = rem.slice(m[0].length);
    } else {
      return false;
    }
  }
  return true;
}

function splitDescendantParts(sel) {
  const parts = [];
  let cur = "";
  let inBracket = false;
  let inQuote = false;
  for (let i = 0; i < sel.length; i++) {
    const ch = sel[i];
    if (ch === '"' && sel[i - 1] !== "\\") inQuote = !inQuote;
    else if (!inQuote && ch === "[") inBracket = true;
    else if (!inQuote && ch === "]") inBracket = false;
    if (!inQuote && !inBracket && /\s/.test(ch)) {
      if (cur) {
        parts.push(cur);
        cur = "";
      }
    } else {
      cur += ch;
    }
  }
  if (cur) parts.push(cur);
  return parts;
}

function matchesCompound(el, sel) {
  return matchesDescendantSelector(el, sel, null);
}

function matchesDescendantSelector(el, sel, stopAt) {
  const parts = splitDescendantParts(sel);
  if (parts.length === 0) return false;
  if (!matchesSimple(el, parts[parts.length - 1])) return false;
  let cur = el.parentNode;
  for (let i = parts.length - 2; i >= 0; i--) {
    let found = false;
    while (cur && cur instanceof MiniElement) {
      if (matchesSimple(cur, parts[i])) {
        found = true;
        const matchedNode = cur;
        cur = cur.parentNode;
        if (stopAt && matchedNode === stopAt && i > 0) return false;
        break;
      }
      if (stopAt && cur === stopAt) break;
      cur = cur.parentNode;
    }
    if (!found) return false;
  }
  return true;
}

function parseAttributes(attrStr, el) {
  const re = /([a-zA-Z0-9_:-]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>` + "`" + `]+)))?/g;
  let m;
  while ((m = re.exec(attrStr)) !== null) {
    const name = m[1].toLowerCase();
    const rawVal = m[2] !== undefined ? m[2] : m[3] !== undefined ? m[3] : m[4] !== undefined ? m[4] : "";
    el.setAttribute(name, decodeEntities(rawVal));
  }
}

function parseHTMLFragment(html) {
  const root = new MiniElement("FRAGMENT");
  const stack = [root];
  const tagRe = /<!--[\s\S]*?-->|<\/([a-zA-Z0-9-]+)\s*>|<([a-zA-Z0-9-]+)((?:"[^"]*"|'[^']*'|[^'">])*)>/g;
  let lastIdx = 0;
  let m;
  while ((m = tagRe.exec(html)) !== null) {
    if (m.index > lastIdx) {
      const txt = decodeEntities(html.slice(lastIdx, m.index));
      if (txt) stack[stack.length - 1].appendChild(txt);
    }
    lastIdx = tagRe.lastIndex;
    if (m[0].startsWith("<!--")) continue;
    if (m[1]) {
      const closeTag = m[1].toUpperCase();
      for (let i = stack.length - 1; i >= 1; i--) {
        if (stack[i].tagName === closeTag) {
          stack.length = i;
          break;
        }
      }
    } else if (m[2]) {
      const tag = m[2].toUpperCase();
      const attrPart = m[3] || "";
      const selfClosing = /\/\s*$/.test(attrPart) || VOID_TAGS.has(tag.toLowerCase());
      const cleanAttrs = attrPart.replace(/\/\s*$/, "");
      const el = new MiniElement(tag);
      parseAttributes(cleanAttrs, el);
      stack[stack.length - 1].appendChild(el);
      if (!selfClosing) {
        stack.push(el);
      }
    }
  }
  if (lastIdx < html.length) {
    const tail = decodeEntities(html.slice(lastIdx));
    if (tail) stack[stack.length - 1].appendChild(tail);
  }
  return root.childNodes.slice();
}

const docRoot = new MiniElement("BODY");
const modalRoot = new MiniElement("DIV");
modalRoot.id = "modal-root";
docRoot.appendChild(modalRoot);

const documentStub = {
  body: docRoot,
  documentElement: docRoot,
  createElement(tag) { return new MiniElement(tag); },
  querySelector(sel) { return docRoot.querySelector(sel); },
  querySelectorAll(sel) { return docRoot.querySelectorAll(sel); },
};

class MiniFormData {
  constructor(form) {
    this._entries = [];
    if (!form || typeof form.querySelectorAll !== "function") return;
    for (const el of form.querySelectorAll("input, textarea, select")) {
      if (!el.name || el.disabled) continue;
      const t = (el.type || "").toLowerCase();
      if (t === "checkbox" || t === "radio") {
        if (el.checked) this._entries.push([el.name, el.getAttribute("value") || "on"]);
      } else {
        this._entries.push([el.name, String(el.value ?? "")]);
      }
    }
  }
  get(k) {
    const hit = this._entries.find(([name]) => name === k);
    return hit ? hit[1] : null;
  }
  getAll(k) {
    return this._entries.filter(([name]) => name === k).map(([, v]) => v);
  }
}

function esc(s) {
  return String(s ?? "")
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;");
}

function kvToObj(s) {
  const out = {};
  for (const line of String(s || "").split(/\r?\n/)) {
    const eq = line.indexOf("=");
    if (eq > 0) out[line.slice(0, eq).trim()] = line.slice(eq + 1).trim();
  }
  return out;
}
function objToKV(obj) {
  return Object.entries(obj || {}).map(([k, v]) => k + "=" + v).join("\n");
}

const pod1 = {
  id: "pod-1",
  slug: "studio",
  display_name: "Studio",
  owner_user_id: "u-alice",
  member_role: "owner",
  encrypted: false,
  locked: false,
  idle_reap_seconds: 120,
  disabled_skills: [],
  bots: [
    { id: "bot-1", pod_id: "pod-1", name: "coder", display_name: "Coder", model: "qwen", archived: false },
    { id: "bot-2", pod_id: "pod-1", name: "old", display_name: "Old Bot", model: "qwen", archived: true },
    { id: "task-1", pod_id: "pod-1", kind: "task", parent_bot_id: "bot-1", name: "task-1", task_title: "Fix modal footer" },
  ],
  vm_status: { state: "active", image: "ratchet-sandbox:latest" },
};

let apiCalls = [];
let toasts = [];
let apiImpl = async () => ({});

const sandbox = {
  document: documentStub,
  window: { location: { hostname: "localhost", origin: "http://localhost" }, avatarTV: {} },
  Event: class { constructor(type) { this.type = type; } },
  URLSearchParams,
  FormData: MiniFormData,
  Uint8Array,
  setTimeout: () => 1,
  clearTimeout: () => {},
  setInterval: () => 1,
  clearInterval: () => {},
  requestAnimationFrame: () => 1,
  POD_LOCKED_EMOJI: "🔒",
  POD_UNLOCKED_EMOJI: "🔓",
  GOLDENEYE_CONFIG_KEYS: [],
  RATCHET_CONFIG_KEYS: [],
  GOLDENEYE_PRESETS: { agent: { id: "agent", label: "Agent", shape: "classic", eyeColor: "#4f9cf9" } },
  GOLDENEYE_SHAPES: ["classic"],
  GOLDENEYE_TORSO_PRESETS: { suit: { id: "suit", label: "Suit" } },
  RATCHET_THEMES: [{ id: "amber", label: "Amber", primaryHex: "#ffb000", secondaryHex: "#cc8800", accentHex: "#ffd060", highlightHex: "#ffffff" }],
  RATCHET_HEAD_SHAPES: [{ id: "crt", label: "CRT" }],
  RATCHET_TORSO_SHAPES: [{ id: "box", label: "Box" }],
  RATCHET_CHEST_STYLES: [{ id: "icon", label: "Icon" }],
  RATCHET_CHEST_ICONS: [{ id: "bolt", label: "Bolt" }],
  PHOSPHOR_THEME_KEYS: {},
  AVATAR_HEADS: [{ id: "ratchet", label: "Ratchet" }],
  podTop: { podId: null, timer: null, paused: false, inflight: false, filter: "", sort: "cpu", showInit: false, vm: null },
  notifPairState: { code: "", pairUri: "", expiresAt: 0, label: "", timer: 0 },
  state: {
    me: { user: "u-alice", username: "alice", role: "admin", webauthn_count: 1, has_unlock_factors: true },
    pods: [pod1],
    logs: [],
    unreadErrors: 0,
    closedPods: new Set(),
    speechHistoryModalBotId: "",
    previewAvatarHead: "",
    previewAvatarConfig: "",
    selectedBotId: "bot-1",
  },
  $: (sel, root = documentStub) => (root && typeof root.querySelector === "function" ? root.querySelector(sel) : null),
  $$: (sel, root = documentStub) => (root && typeof root.querySelectorAll === "function" ? root.querySelectorAll(sel) : []),
  esc,
  escAttr: esc,
  num: (v, def) => (v !== undefined && v !== null && v !== "" ? v : def),
  kvToObj,
  objToKV,
  fmtDate: (d) => String(d || ""),
  fmtBytes: (n) => String(n || 0) + " B",
  fmtRelativeUntil: () => "in 12h",
  shortModel: (m) => String(m || ""),
  isAdmin: () => sandbox.state.me.role === "admin",
  isNarrowWorkspace: () => false,
  pushMobileBackLayer: () => {},
  popMobileBackLayer: () => {},
  stopPodTopPolling: () => {},
  stopPairCountdown: () => {},
  startPairCountdown: () => {},
  stopSSHPairCountdown: () => {},
  syncAvatarTVMeta: () => {},
  isPodLocked: (p) => Boolean(p && p.encrypted && p.locked),
  isPodOwner: () => true,
  isTaskBot: (b) => Boolean(b && b.kind === "task"),
  botLabel: (b) => (b && (b.task_title || b.display_name || b.name)) || "",
  findBot: (id) => {
    for (const p of sandbox.state.pods) {
      for (const b of p.bots || []) if (b.id === id) return b;
    }
    return null;
  },
  findPodForBot: (id) => sandbox.state.pods.find((p) => (p.bots || []).some((b) => b.id === id)) || null,
  findParentBot: (taskId) => {
    const t = sandbox.findBot(taskId);
    return t && t.parent_bot_id ? sandbox.findBot(t.parent_bot_id) : null;
  },
  selectedBot: () => sandbox.findBot(sandbox.state.selectedBotId),
  activePodBots: (p) => (p.bots || []).filter((b) => !b.archived && b.kind !== "task"),
  archivedPodBots: (p) => (p.bots || []).filter((b) => b.archived && b.kind !== "task"),
  openTasksOf: () => [],
  closedTasksOf: () => [],
  botStateOf: () => ({ state: "sleeping" }),
  isBotActive: () => false,
  normalizeAvatarHead: (h) => h || "ratchet",
  parseBotGoldeneyeConfig: () => ({ preset: "agent", shape: "classic", eyeColor: "#4f9cf9", texture: "", torsoPreset: "auto", torsoStyle: "auto", torsoTexture: "", retro: {} }),
  parseBotRatchetConfig: () => ({ ratchetTheme: "amber", ratchetColors: {}, headShape: "crt", torsoShape: "box", chestStyle: "icon", chestIcon: "bolt", chestSvg: "" }),
  resolveRatchetPalette: (r) => ({ primaryHex: "#ffb000", secondaryHex: "#cc8800", accentHex: "#ffd060", highlightHex: "#ffffff", ...r }),
  phosphorThemeOptions: () => "",
  renderVoiceOptions: () => '<option value="default">Default</option>',
  renderVoiceStyleOptions: () => '<option value="">None</option>',
  ttsServerEnabled: () => true,
  wireBotVoiceStyle: () => () => {},
  fetchTtsVoices: async () => [],
  renderSkillChecks: () => "",
  renderPodExtraPackagesSection: () => '<div data-mock-packages="1"></div>',
  renderPodFirewallSection: () => '<div data-mock-firewall="1"></div>',
  wirePodExtraPackagesControls: () => {},
  wirePodFirewallControls: () => {},
  loadPodVMPane: async () => {},
  loadPodBinariesPane: async () => {},
  loadPodWebhooksPane: async () => {},
  loadPodSkillsPane: async () => {},
  paintPodBotsThumbnails: () => {},
  refreshOpenPodBotsPane: () => {},
  podTopTableHead: () => "<thead></thead>",
  renderPodTopUI: () => {},
  fetchPodTop: async () => {},
  wirePodTopControls: () => {},
  getSpeechBucket: () => ({ items: [], hasMore: false, loading: false, loadingOlder: false }),
  loadSpeechHistory: async () => {},
  renderSpeechLogListHTML: () => "",
  updateSpeechLogToolbar: () => {},
  markAllErrorLogsRead: () => {},
  refreshLogs: async () => {},
  renderLogItems: () => "<div>no logs</div>",
  renderHeader: () => {},
  renderSidebar: () => {},
  syncWorkspacePane: () => {},
  updateMe: () => {},
  refreshPods: async () => {},
  persistClosedPods: () => {},
  selectBot: () => {},
  applyUnlockedPodState: () => {},
  terminalCtrlsForPod: () => [],
  has7zMagic: () => true,
  uploadWorkspaceArchive7z: async () => {},
  createTaskForBot: async (botId, payload) => {
    return apiImpl("/api/tasks/create", { method: "POST", body: { botId, ...payload } });
  },
  updateTaskById: async (taskId, fields) => {
    return apiImpl("/api/tasks/update", { method: "PUT", body: { taskId, ...fields } });
  },
  closeTaskById: async (taskId, payload) => {
    return apiImpl("/api/tasks/close", { method: "POST", body: { taskId, ...payload } });
  },
  collectBot: (form) => {
    const fd = new MiniFormData(form);
    return {
      name: String(fd.get("name") || "").trim(),
      display_name: String(fd.get("display_name") || "").trim(),
    };
  },
  toast: (msg, kind) => { toasts.push({ msg, kind }); },
  api: async (url, opts) => {
    apiCalls.push({ url, opts });
    return apiImpl(url, opts);
  },
};

vm.createContext(sandbox);
for (const envKey of [
  "MODAL_INFRA",
  "TASK_MODALS",
  "SPEECH_MODAL",
  "POD_TOP_MODAL",
  "BOT_MODAL",
  "UNLOCK_POD",
  "UNLOCK_SUBMIT",
  "COLLECT_POD",
  "SAVE_POD_AND_BOT",
  "ACCOUNT_AND_ADMIN",
  "NOTIFICATIONS",
  "TTS_PRON",
  "LOGS_MODAL",
  "DESTROY_TMUX",
]) {
  vm.runInContext(process.env[envKey], sandbox);
}

function assertPinnedFooterOutsideBody(label, expectedFormId) {
  const modal = modalRoot.querySelector(".modal");
  assert.ok(modal, label + ": .modal must exist");
  const head = modal.querySelector(".modal-head");
  const body = modal.querySelector(".modal-body");
  const foot = modal.querySelector(".modal-foot");
  assert.ok(head && body && foot, label + ": .modal-head, .modal-body, and .modal-foot must all exist");
  assert.equal(foot.parentElement, modal, label + ": .modal-foot must be a direct child of .modal");
  assert.equal(foot.closest(".modal-body"), null, label + ": .modal-foot must NOT be inside .modal-body");
  assert.equal(body.querySelector(".modal-foot"), null, label + ": .modal-body must contain zero .modal-foot");
  const kids = modal.children;
  assert.equal(kids.length, 3, label + ": .modal must have exactly 3 direct children (head, body, foot)");
  assert.equal(kids[0], head);
  assert.equal(kids[1], body);
  assert.equal(kids[2], foot);
  if (expectedFormId) {
    const form = body.querySelector("form#" + expectedFormId);
    assert.ok(form, label + ": .modal-body must contain form#" + expectedFormId);
    assert.equal(form.querySelector('button[type="submit"]'), null, label + ": submit button must NOT remain inside form");
    const submitBtn = foot.querySelector('button[type="submit"][form="' + expectedFormId + '"]');
    assert.ok(submitBtn, label + ': .modal-foot must contain button[type="submit"][form="' + expectedFormId + '"]');
    assert.equal(vm.runInContext("findFormSubmitButton", sandbox)(form), submitBtn, label + ": findFormSubmitButton(form) must locate external submit button");
    return { modal, body, foot, form, submitBtn };
  }
  return { modal, body, foot };
}

function assertNoModalFooter(label) {
  const modal = modalRoot.querySelector(".modal");
  assert.ok(modal, label + ": .modal must exist");
  assert.equal(modal.querySelector(".modal-foot"), null, label + ": must not render an empty .modal-foot");
  assert.equal(modal.children.length, 2, label + ": .modal must have only .modal-head and .modal-body");
}

(async () => {
  // 1. openModal & setModalFooter infrastructure:
  vm.runInContext('openModal("Plain Info", "<p>Read-only body</p>")', sandbox);
  assertNoModalFooter("openModal without footerHTML");

  const bodyOnly = modalRoot.querySelector(".modal-body");
  sandbox.tmpBody = bodyOnly;
  vm.runInContext('setModalFooter(tmpBody, "<button type=\\"button\\" class=\\"btn\\">Done</button>", { className: "modal-foot-split", attrs: { "data-test-foot": "1" } })', sandbox);
  const attached = assertPinnedFooterOutsideBody("setModalFooter attach");
  assert.equal(attached.foot.classList.contains("modal-foot-split"), true);
  assert.equal(attached.foot.getAttribute("data-test-foot"), "1");

  // Updating via setModalFooter mutates existing .modal-foot in place (never duplicates):
  vm.runInContext('setModalFooter(tmpBody, "<button type=\\"button\\" class=\\"btn primary\\">Updated</button>")', sandbox);
  assert.equal(modalRoot.querySelectorAll(".modal-foot").length, 1);
  assert.ok(modalRoot.querySelector(".modal-foot").textContent.includes("Updated"));

  // Clearing via setModalFooter(el, "") removes .modal-foot completely:
  vm.runInContext('setModalFooter(tmpBody, "")', sandbox);
  assertNoModalFooter("setModalFooter clear");

  // Non-footer modals render zero .modal-foot:
  vm.runInContext('openPodTopModal("pod-1")', sandbox);
  assertNoModalFooter("openPodTopModal");
  vm.runInContext('openSpeechHistoryModal("bot-1")', sandbox);
  assertNoModalFooter("openSpeechHistoryModal");
  await vm.runInContext("openLogsModal()", sandbox);
  assertNoModalFooter("openLogsModal");

  // 2. openPodModal (Edit Pod & New Pod), switchTab footer visibility, updateRestoreSubmitLabel, and savePod:
  vm.runInContext("openPodModal(state.pods[0])", sandbox);
  const editPod = assertPinnedFooterOutsideBody("openPodModal (edit)", "pod-settings-form");
  assert.equal(editPod.foot.hasAttribute("data-pod-form-footer"), true);
  assert.equal(editPod.foot.hidden, false);
  assert.equal(editPod.submitBtn.textContent, "Save Changes");

  // Switching to non-form tabs hides .modal-foot[data-pod-form-footer]; switching back shows it:
  for (const hiddenTab of ["bots", "vm", "binaries", "webhooks", "skills", "danger"]) {
    const tabBtn = editPod.modal.querySelector('.tab[data-tab="' + hiddenTab + '"]');
    assert.ok(tabBtn, "missing pod tab " + hiddenTab);
    sandbox.curTabBtn = tabBtn;
    vm.runInContext("switchTab(curTabBtn)", sandbox);
    assert.equal(editPod.foot.hidden, true, "Pod .modal-foot must be hidden on tab " + hiddenTab);
  }
  for (const formTab of ["general", "runtime", "access"]) {
    const tabBtn = editPod.modal.querySelector('.tab[data-tab="' + formTab + '"]');
    sandbox.curTabBtn = tabBtn;
    vm.runInContext("switchTab(curTabBtn)", sandbox);
    assert.equal(editPod.foot.hidden, false, "Pod .modal-foot must be visible on tab " + formTab);
  }

  // Opening Pod Settings directly on initialTab: "bots" mounts .modal-foot hidden immediately:
  vm.runInContext('openPodModal(state.pods[0], { initialTab: "bots" })', sandbox);
  assert.equal(modalRoot.querySelector(".modal-foot[data-pod-form-footer]").hidden, true);

  // savePod on Edit Pod disables external submit button with "Saving…" and restores on error/completion:
  vm.runInContext("openPodModal(state.pods[0])", sandbox);
  const editPod2 = assertPinnedFooterOutsideBody("openPodModal (savePod edit)", "pod-settings-form");
  let rejectSavePod;
  apiImpl = () => new Promise((_, rej) => { rejectSavePod = rej; });
  sandbox.activeForm = editPod2.form;
  const savePodP = vm.runInContext("savePod(activeForm)", sandbox);
  assert.equal(editPod2.submitBtn.disabled, true);
  assert.equal(editPod2.submitBtn.textContent, "Saving…");
  rejectSavePod(new Error("boom"));
  await savePodP;
  assert.equal(editPod2.submitBtn.disabled, false);
  assert.equal(editPod2.submitBtn.textContent, "Save Changes");

  // openPodModal (New Pod): updateRestoreSubmitLabel & savePod ("Creating…" and restore-file branch):
  vm.runInContext("openPodModal(null)", sandbox);
  const newPod = assertPinnedFooterOutsideBody("openPodModal (new)", "pod-settings-form");
  assert.equal(newPod.submitBtn.textContent, "Create Pod");

  vm.runInContext('newPodRestore.file = { name: "backup.7z", size: 128 }; newPodRestore.kind = "7z"; updateRestoreSubmitLabel();', sandbox);
  assert.equal(newPod.submitBtn.textContent, "Create & Restore Pod");
  vm.runInContext('newPodRestore.kind = "fido"; newPodRestore.useRecovery = false; updateRestoreSubmitLabel();', sandbox);
  assert.equal(newPod.submitBtn.textContent, "🔑 Touch Key, Create & Restore");
  vm.runInContext('newPodRestore.useRecovery = true; updateRestoreSubmitLabel();', sandbox);
  assert.equal(newPod.submitBtn.textContent, "Create & Restore Pod");

  // Exercise newPodRestore.file submit button disabling & restoration in savePod:
  vm.runInContext('newPodRestore.kind = "7z"; newPodRestore.useRecovery = false; updateRestoreSubmitLabel();', sandbox);
  let rejectRestoreCreate;
  apiImpl = () => new Promise((_, rej) => { rejectRestoreCreate = rej; });
  sandbox.activeForm = newPod.form;
  const restoreSaveP = vm.runInContext("savePod(activeForm)", sandbox);
  assert.equal(newPod.submitBtn.disabled, true, "restore-branch savePod must disable external submit button");
  rejectRestoreCreate(new Error("restore failed"));
  await restoreSaveP;
  assert.equal(newPod.submitBtn.disabled, false, "restore-branch savePod must re-enable external submit button");
  assert.equal(newPod.submitBtn.textContent, "Create & Restore Pod");

  // Clear restore file and test standard New Pod "Creating…" busy state:
  vm.runInContext('newPodRestore.file = null; newPodRestore.kind = ""; updateRestoreSubmitLabel();', sandbox);
  assert.equal(newPod.submitBtn.textContent, "Create Pod");
  let resolveNewPod;
  apiImpl = () => new Promise((res) => { resolveNewPod = res; });
  const createPodP = vm.runInContext("savePod(activeForm)", sandbox);
  assert.equal(newPod.submitBtn.disabled, true);
  assert.equal(newPod.submitBtn.textContent, "Creating…");
  resolveNewPod({ id: "pod-2" });
  await createPodP;
  assert.equal(modalRoot.childElementCount, 0, "closeModal empties #modal-root after create");

  // 3. openBotModal (New Bot & Edit Bot):
  apiImpl = async () => ({ skills: [] });
  vm.runInContext('openBotModal(null, "pod-1")', sandbox);
  const newBot = assertPinnedFooterOutsideBody("openBotModal (new)", "bot-settings-form");
  assert.equal(newBot.submitBtn.textContent, "Create Bot");
  newBot.form.querySelector("#bot-name-input").value = "helper";
  let rejectBotCreate;
  apiImpl = () => new Promise((_, rej) => { rejectBotCreate = rej; });
  sandbox.activeForm = newBot.form;
  const saveBotP = vm.runInContext("saveBot(activeForm)", sandbox);
  assert.equal(newBot.submitBtn.disabled, true);
  rejectBotCreate(new Error("bot error"));
  await saveBotP;
  assert.equal(newBot.submitBtn.disabled, false);

  apiImpl = async () => ({ skills: [] });
  vm.runInContext('openBotModal(state.pods[0].bots[0], "pod-1", { fromPodBots: true })', sandbox);
  const editBot = assertPinnedFooterOutsideBody("openBotModal (edit)", null);
  assert.ok(editBot.foot.querySelector("#bot-modal-compact-btn"), "#bot-modal-compact-btn must be in .modal-foot");
  assert.ok(editBot.foot.querySelector("#bot-autosave-status"), "#bot-autosave-status must be in .modal-foot");
  assert.ok(editBot.foot.querySelector('[data-action="back-to-pod-bots"]'), "← Pod Bots button must be in .modal-foot");
  assert.ok(editBot.foot.querySelector('[data-action="archive-bot-from-modal"]'), "Archive Bot button must be in .modal-foot");
  assert.equal(editBot.body.querySelector("#bot-modal-compact-btn"), null);
  assert.equal(editBot.body.querySelector("#bot-autosave-status"), null);

  vm.runInContext('openBotModal(state.pods[0].bots[1], "pod-1")', sandbox);
  const archivedBot = assertPinnedFooterOutsideBody("openBotModal (archived)", null);
  assert.ok(archivedBot.foot.querySelector('[data-action="unarchive-bot-from-modal"]'), "Restore Bot button must be in .modal-foot");

  // 4. Task modals (openEditTaskModal, openCloseTaskModal):
  vm.runInContext("openEditTaskModal(state.pods[0].bots[2])", sandbox);
  const taskEdit = assertPinnedFooterOutsideBody("openEditTaskModal", "task-edit-form");
  assert.equal(taskEdit.submitBtn.textContent, "Save");
  taskEdit.form.querySelector('input[name="title"]').value = "Renamed task";
  let rejectTaskEdit;
  apiImpl = () => new Promise((_, rej) => { rejectTaskEdit = rej; });
  sandbox.activeForm = taskEdit.form;
  const saveEditP = vm.runInContext("saveEditTask(activeForm)", sandbox);
  assert.equal(taskEdit.submitBtn.disabled, true);
  rejectTaskEdit(new Error("fail"));
  await saveEditP;
  assert.equal(taskEdit.submitBtn.disabled, false);
  assert.equal(sandbox.state.pods[0].bots[2].task_title, "Fix modal footer", "failed edit must not change local task state");

  vm.runInContext("openCloseTaskModal(state.pods[0].bots[2])", sandbox);
  const taskClose = assertPinnedFooterOutsideBody("openCloseTaskModal", "task-close-form");
  assert.equal(taskClose.submitBtn.textContent, "Close Task");
  const notifyCb = taskClose.form.querySelector('input[name="notify_parent"]');
  notifyCb.checked = true;
  notifyCb.dispatchEvent({ type: "change" });
  assert.equal(taskClose.submitBtn.textContent, "Close & Notify Parent");
  let rejectTaskClose;
  apiImpl = () => new Promise((_, rej) => { rejectTaskClose = rej; });
  sandbox.activeForm = taskClose.form;
  const saveCloseP = vm.runInContext("saveCloseTask(activeForm)", sandbox);
  assert.equal(taskClose.submitBtn.disabled, true);
  rejectTaskClose(new Error("fail"));
  await saveCloseP;
  assert.equal(taskClose.submitBtn.disabled, false);

  // 5. Async & remaining migrated modals:
  // 5a. Account · Image Generation:
  apiImpl = async (url) =>
    url === "/api/account/image-settings/models"
      ? { models: ["gpt-image-1", "dall-e-3"], recommended: "gpt-image-1" }
      : { user: "alice", has_api_key: true, api_key_hint: "sk-…1234", image_model: "gpt-image-1" };
  await vm.runInContext("openAccountImageSettingsModal()", sandbox);
  await new Promise((r) => setImmediate(r));
  const imgModal = assertPinnedFooterOutsideBody("openAccountImageSettingsModal", "account-image-settings-form");
  assert.ok(imgModal.foot.querySelector('[data-action="clear-account-image-key"]'));
  assert.ok(imgModal.foot.querySelector('[data-action="close-modal"]'));
  let rejectImgSave;
  apiImpl = () => new Promise((_, rej) => { rejectImgSave = rej; });
  sandbox.activeForm = imgModal.form;
  const saveImgP = vm.runInContext("saveAccountImageSettings(activeForm)", sandbox);
  assert.equal(imgModal.submitBtn.disabled, true);
  rejectImgSave(new Error("fail"));
  await saveImgP;
  assert.equal(imgModal.submitBtn.disabled, false);

  // 5b. Account Profile (standard & welcome):
  apiImpl = async () => ({ id: "u-alice", username: "alice", display_name: "Alice", email: "a@b.c", role: "admin" });
  await vm.runInContext("openAccountProfileModal({ welcome: true })", sandbox);
  const profModal = assertPinnedFooterOutsideBody("openAccountProfileModal", "account-profile-form");
  assert.ok(profModal.foot.textContent.includes("Skip for now"));
  let rejectProfSave;
  apiImpl = () => new Promise((_, rej) => { rejectProfSave = rej; });
  sandbox.activeForm = profModal.form;
  const saveProfP = vm.runInContext("saveAccountProfile(activeForm)", sandbox);
  assert.equal(profModal.submitBtn.disabled, true);
  rejectProfSave(new Error("fail"));
  await saveProfP;
  assert.equal(profModal.submitBtn.disabled, false);

  // 5c. Edit User:
  vm.runInContext('adminUsersCache = [{ id: "u-bob", username: "bob", display_name: "Bob", role: "user", disabled: false }]; openAdminEditUserModal("u-bob");', sandbox);
  const editUserModal = assertPinnedFooterOutsideBody("openAdminEditUserModal", "admin-edit-user-form");
  assert.ok(editUserModal.foot.querySelector('[data-action="open-admin-users"]'));
  let rejectEditUserSave;
  apiImpl = () => new Promise((_, rej) => { rejectEditUserSave = rej; });
  sandbox.activeForm = editUserModal.form;
  const saveUserP = vm.runInContext("saveAdminEditUser(activeForm)", sandbox);
  assert.equal(editUserModal.submitBtn.disabled, true);
  rejectEditUserSave(new Error("fail"));
  await saveUserP;
  assert.equal(editUserModal.submitBtn.disabled, false);

  // 5d. Notifications & Android App (no footer while loading, pinned footer after load, cleared on reload error):
  let resolveNotifLoad;
  apiImpl = (url) =>
    new Promise((res) => {
      if (url === "/api/account/notifications") resolveNotifLoad = () => res({ enabled: true, replies_mode: "unfocused" });
      else res({ devices: [] });
    });
  await vm.runInContext("openNotificationsModal()", sandbox);
  assertNoModalFooter("openNotificationsModal (while loading)");
  resolveNotifLoad();
  await new Promise((r) => setImmediate(r));
  const notifModal = assertPinnedFooterOutsideBody("openNotificationsModal", "notification-prefs-form");
  assert.ok(notifModal.foot.querySelector('[data-action="close-modal"]'));
  let rejectNotifSave;
  apiImpl = () => new Promise((_, rej) => { rejectNotifSave = rej; });
  sandbox.activeForm = notifModal.form;
  const saveNotifP = vm.runInContext("saveNotificationPrefs(activeForm)", sandbox);
  assert.equal(notifModal.submitBtn.disabled, true);
  rejectNotifSave(new Error("fail"));
  await saveNotifP;
  assert.equal(notifModal.submitBtn.disabled, false);

  apiImpl = async () => { throw new Error("network down"); };
  await vm.runInContext("reloadNotificationsBody()", sandbox);
  assertNoModalFooter("openNotificationsModal (cleared on reload error)");

  // 5e. Global TTS Pronunciation Guide:
  apiImpl = async () => ({ rules: [{ term: "doctl", spoken: "Doe cuttle" }] });
  await vm.runInContext("openTtsPronunciationsModal()", sandbox);
  const ttsModal = assertPinnedFooterOutsideBody("openTtsPronunciationsModal", "tts-pronunciations-form");
  assert.ok(ttsModal.foot.querySelector('[data-action="add-tts-pron-row"]'));
  assert.ok(ttsModal.foot.querySelector('[data-action="reset-tts-pron-defaults"]'));
  let rejectTtsSave;
  apiImpl = () => new Promise((_, rej) => { rejectTtsSave = rej; });
  sandbox.activeForm = ttsModal.form;
  const saveTtsP = vm.runInContext("saveTtsPronunciations(activeForm)", sandbox);
  assert.equal(ttsModal.submitBtn.disabled, true);
  rejectTtsSave(new Error("fail"));
  await saveTtsP;
  assert.equal(ttsModal.submitBtn.disabled, false);

  // 5f. Unlock Pod (WebAuthn card has no footer; switching to Recovery Key pins footer; switching back clears footer):
  vm.runInContext('openUnlockPodModal("pod-1")', sandbox);
  assertNoModalFooter("openUnlockPodModal (webauthn mode)");
  vm.runInContext('unlockModalMode = "recovery"; { const mb = $("#modal-root .modal-body"); mb.innerHTML = renderUnlockPodBody(state.pods[0]); setModalFooter(mb, renderUnlockPodFooter(state.pods[0]), { className: "modal-foot-split" }); }', sandbox);
  const unlockRec = assertPinnedFooterOutsideBody("openUnlockPodModal (recovery mode)", "unlock-pod-recovery-form");
  assert.ok(unlockRec.foot.querySelector('[data-action="unlock-switch-mode"][data-mode="webauthn"]'));
  unlockRec.form.querySelector("#unlock-recovery-input").value = "RATCHET-RK-TEST";
  let rejectUnlockRec;
  apiImpl = () => new Promise((_, rej) => { rejectUnlockRec = rej; });
  sandbox.activeForm = unlockRec.form;
  const unlockRecP = vm.runInContext("submitUnlockPodRecovery(activeForm)", sandbox);
  assert.equal(unlockRec.submitBtn.disabled, true);
  rejectUnlockRec(new Error("bad key"));
  await unlockRecP;
  assert.equal(unlockRec.submitBtn.disabled, false);
  vm.runInContext('unlockModalMode = "webauthn"; { const mb = $("#modal-root .modal-body"); mb.innerHTML = renderUnlockPodBody(state.pods[0]); setModalFooter(mb, renderUnlockPodFooter(state.pods[0]), { className: "modal-foot-split" }); }', sandbox);
  assertNoModalFooter("openUnlockPodModal (switched back to webauthn)");

  // 5g. Destroy Running tmux Session?:
  vm.runInContext("openDestroyPodTerminalModal(state.pods[0])", sandbox);
  const destroyModal = assertPinnedFooterOutsideBody("openDestroyPodTerminalModal", null);
  assert.ok(destroyModal.foot.querySelector('[data-action="close-modal"]'));
  assert.ok(destroyModal.foot.querySelector('[data-action="term-destroy-confirm"][data-pod-id="pod-1"]'));

  // 6. Defensive hardening (Finding 3):
  // 6a. setModalFooter(null, ...) is a safe no-op that never touches an open modal:
  assert.equal(vm.runInContext('setModalFooter(null, "<button>Bad</button>")', sandbox), null);
  assert.ok(modalRoot.querySelector('.modal-foot [data-action="term-destroy-confirm"]'), "open modal footer must not be overwritten by setModalFooter(null)");

  // 6b. setModalFooter ignores any .modal-foot inside .modal-body and only manages direct child of .modal:
  vm.runInContext('openModal("Nested Check", "<div class=\\"modal-foot\\" data-nested=\\"1\\">inner</div>")', sandbox);
  assert.equal(modalRoot.querySelector(".modal").children.length, 2, "no direct .modal-foot yet");
  sandbox.nestedBody = modalRoot.querySelector(".modal-body");
  vm.runInContext('setModalFooter(nestedBody, "<button type=\\"button\\">Outer</button>", { attrs: "data-single=\'alpha beta\' data-dbl=\\"a&amp;b\\" data-flag data-num=42" })', sandbox);
  const nestedCheck = modalRoot.querySelector(".modal");
  assert.equal(nestedCheck.children.length, 3, "setModalFooter must create direct child .modal-foot instead of mutating inner .modal-foot");
  assert.equal(nestedCheck.children[1].querySelector("[data-nested]").textContent, "inner");
  const directFoot = nestedCheck.children[2];
  assert.equal(directFoot.getAttribute("data-single"), "alpha beta");
  assert.equal(directFoot.getAttribute("data-dbl"), "a&b");
  assert.equal(directFoot.getAttribute("data-flag"), "");
  assert.equal(directFoot.getAttribute("data-num"), "42");

  // 6c. openModal escapes opts.footerClass via escAttr:
  vm.runInContext('openModal("Esc Check", "<p>Body</p>", { footerHTML: "<button type=\\"button\\">OK</button>", footerClass: "split\\" data-injected=\\"1" })', sandbox);
  const escFoot = modalRoot.querySelector(".modal").children[2];
  assert.equal(escFoot.hasAttribute("data-injected"), false, "footerClass must be escaped via escAttr");

  // 7. Stale async response & cross-modal race guards (Finding 1):
  // 7a. Closing an async modal before fetch resolves/rejects leaves #modal-root empty (and fires zero follow-up model fetches):
  for (const [label, openCode, failMode] of [
    ["Account Profile (resolve after close)", "openAccountProfileModal()", false],
    ["Account Profile (reject after close)", "openAccountProfileModal()", true],
    ["Image Settings (resolve after close)", "openAccountImageSettingsModal()", false],
    ["Image Settings (reject after close)", "openAccountImageSettingsModal()", true],
    ["Notifications (resolve after close)", "openNotificationsModal()", false],
    ["Notifications (reject after close)", "openNotificationsModal()", true],
    ["TTS Pronunciations (resolve after close)", "openTtsPronunciationsModal()", false],
    ["TTS Pronunciations (reject after close)", "openTtsPronunciationsModal()", true],
  ]) {
    const pending = [];
    apiCalls = [];
    apiImpl = (url) =>
      new Promise((res, rej) => {
        pending.push({ url, res, rej });
      });
    const openPromise = vm.runInContext(openCode, sandbox);
    const staleBody = modalRoot.querySelector(".modal-body");
    const staleModal = modalRoot.querySelector(".modal");
    assert.equal(staleBody.isConnected, true);
    vm.runInContext("closeModal()", sandbox);
    assert.equal(modalRoot.childElementCount, 0);
    assert.equal(staleBody.isConnected, false, label + ": detached .modal-body must have isConnected === false");
    assert.equal(staleModal.isConnected, false, label + ": detached .modal must have isConnected === false");
    sandbox.staleBody = staleBody;
    assert.equal(vm.runInContext('setModalFooter(staleBody, "<button>Stale</button>")', sandbox), null, label + ": setModalFooter on detached body must return null");

    for (const p of pending) {
      if (failMode) p.rej(new Error("late failure"));
      else if (p.url === "/api/account/image-settings") p.res({ user: "alice", has_api_key: true, image_model: "gpt-image-1" });
      else if (p.url === "/api/account/profile") p.res({ id: "u-alice", username: "alice", role: "admin" });
      else if (p.url === "/api/account/notifications") p.res({ enabled: true });
      else if (p.url === "/api/push/devices") p.res({ devices: [] });
      else if (p.url === "/api/account/tts-pronunciations") p.res({ rules: [] });
      else p.res({});
    }
    await openPromise;
    await new Promise((r) => setImmediate(r));
    assert.equal(modalRoot.childElementCount, 0, label + ": #modal-root must remain empty after stale settlement");
    assert.equal(
      apiCalls.some((c) => c.url === "/api/account/image-settings/models"),
      false,
      label + ": closed Image Settings modal must not fire POST /api/account/image-settings/models"
    );
  }

  // 7b. Switching to another modal while async loader is in flight never clobbers the newly opened modal's body or footer:
  for (const [label, openCode] of [
    ["Account Profile -> Edit Task", "openAccountProfileModal()"],
    ["Image Settings -> Edit Task", "openAccountImageSettingsModal()"],
    ["Notifications -> Edit Task", "openNotificationsModal()"],
    ["TTS Pronunciations -> Edit Task", "openTtsPronunciationsModal()"],
  ]) {
    const pending = [];
    apiImpl = (url) =>
      new Promise((res) => {
        pending.push({ url, res });
      });
    const openPromise = vm.runInContext(openCode, sandbox);
    // User immediately switches to Edit Task modal before async fetch settles:
    vm.runInContext("openEditTaskModal(state.pods[0].bots[2])", sandbox);
    const activeTaskModal = modalRoot.querySelector(".modal");
    for (const p of pending) {
      if (p.url === "/api/account/image-settings") p.res({ user: "alice", has_api_key: true, image_model: "gpt-image-1" });
      else if (p.url === "/api/account/profile") p.res({ id: "u-alice", username: "alice", role: "admin" });
      else if (p.url === "/api/account/notifications") p.res({ enabled: true });
      else if (p.url === "/api/push/devices") p.res({ devices: [] });
      else if (p.url === "/api/account/tts-pronunciations") p.res({ rules: [] });
      else p.res({});
    }
    await openPromise;
    await new Promise((r) => setImmediate(r));
    assert.equal(modalRoot.querySelector(".modal"), activeTaskModal, label + ": active modal instance must remain Edit Task");
    const checkTask = assertPinnedFooterOutsideBody(label, "task-edit-form");
    assert.equal(checkTask.submitBtn.textContent, "Save", label + ": Edit Task footer must not be overwritten");
  }

  // 7c. clearAccountImageKey cross-modal race: clicking Clear Saved Key and switching to Pod Settings mid-flight
  //     must NOT overwrite Pod Settings' .modal-body or .modal-foot:
  apiImpl = async (url) =>
    url === "/api/account/image-settings/models"
      ? { models: ["gpt-image-1"], recommended: "gpt-image-1" }
      : { user: "alice", has_api_key: true, api_key_hint: "sk-…1234", image_model: "gpt-image-1" };
  await vm.runInContext("openAccountImageSettingsModal()", sandbox);
  await new Promise((r) => setImmediate(r));
  assertPinnedFooterOutsideBody("clearAccountImageKey setup", "account-image-settings-form");

  let resolveClearPut;
  apiCalls = [];
  apiImpl = (url, opts) => {
    if (url === "/api/account/image-settings" && opts && opts.method === "PUT") {
      return new Promise((res) => { resolveClearPut = res; });
    }
    if (url === "/api/me") return Promise.resolve({ user: "u-alice", username: "alice", role: "admin" });
    return Promise.resolve({ user: "alice", has_api_key: false, image_model: "gpt-image-1" });
  };
  const clearPromise = vm.runInContext("clearAccountImageKey()", sandbox);
  // User closes Image Settings and opens Pod Settings while PUT /api/account/image-settings is in flight:
  vm.runInContext("openPodModal(state.pods[0])", sandbox);
  const activePodModal = modalRoot.querySelector(".modal");
  resolveClearPut({});
  await clearPromise;
  await new Promise((r) => setImmediate(r));
  assert.equal(modalRoot.querySelector(".modal"), activePodModal, "Pod Settings modal must remain active");
  const checkPod = assertPinnedFooterOutsideBody("clearAccountImageKey -> Pod Settings", "pod-settings-form");
  assert.equal(checkPod.submitBtn.textContent, "Save Changes");
  assert.equal(
    apiCalls.some((c) => c.url === "/api/account/image-settings" && (!c.opts || !c.opts.method)),
    false,
    "reloadAccountImageSettingsModalBody must not even re-fetch GET /api/account/image-settings when another modal is open"
  );

  // 7d. clearAccountImageKey race during the follow-up GET /api/account/image-settings reload, plus normal stayed-open reload:
  apiImpl = async (url) =>
    url === "/api/account/image-settings/models"
      ? { models: ["gpt-image-1"], recommended: "gpt-image-1" }
      : { user: "alice", has_api_key: true, api_key_hint: "sk-…1234", image_model: "gpt-image-1" };
  await vm.runInContext("openAccountImageSettingsModal()", sandbox);
  await new Promise((r) => setImmediate(r));
  assert.ok(modalRoot.querySelector('.modal-foot [data-action="clear-account-image-key"]'));

  // Stayed-open clearAccountImageKey removes Clear Saved Key button from .modal-foot:
  apiImpl = async (url) => {
    if (url === "/api/me") return { user: "u-alice", username: "alice", role: "admin" };
    return { user: "alice", has_api_key: false, image_model: "gpt-image-1" };
  };
  await vm.runInContext("clearAccountImageKey()", sandbox);
  const afterClear = assertPinnedFooterOutsideBody("clearAccountImageKey stayed-open", "account-image-settings-form");
  assert.equal(afterClear.foot.querySelector('[data-action="clear-account-image-key"]'), null, "Clear Saved Key button must be removed once has_api_key=false");

  // Switch-during-reload GET /api/account/image-settings:
  apiImpl = async (url) =>
    url === "/api/account/image-settings/models"
      ? { models: ["gpt-image-1"], recommended: "gpt-image-1" }
      : { user: "alice", has_api_key: true, api_key_hint: "sk-…1234", image_model: "gpt-image-1" };
  await vm.runInContext("openAccountImageSettingsModal()", sandbox);
  await new Promise((r) => setImmediate(r));
  let resolveReloadGet;
  apiImpl = (url, opts) => {
    if (url === "/api/account/image-settings" && (!opts || !opts.method)) {
      return new Promise((res) => { resolveReloadGet = res; });
    }
    return Promise.resolve({});
  };
  const clearP2 = vm.runInContext("clearAccountImageKey()", sandbox);
  await new Promise((r) => setImmediate(r));
  assert.equal(typeof resolveReloadGet, "function", "reload GET /api/account/image-settings should now be in flight");
  vm.runInContext("openPodModal(state.pods[0])", sandbox);
  const activePodModal2 = modalRoot.querySelector(".modal");
  resolveReloadGet({ user: "alice", has_api_key: false, image_model: "gpt-image-1" });
  await clearP2;
  await new Promise((r) => setImmediate(r));
  assert.equal(modalRoot.querySelector(".modal"), activePodModal2);
  assertPinnedFooterOutsideBody("clearAccountImageKey reload-GET race -> Pod Settings", "pod-settings-form");
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`

	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(
		os.Environ(),
		"MODAL_INFRA="+modalInfraJS,
		"TASK_MODALS="+taskModalsJS,
		"SPEECH_MODAL="+speechModalJS,
		"POD_TOP_MODAL="+podTopModalJS,
		"BOT_MODAL="+botModalJS,
		"UNLOCK_POD="+unlockPodJS,
		"UNLOCK_SUBMIT="+unlockSubmitJS,
		"COLLECT_POD="+collectPodJS,
		"SAVE_POD_AND_BOT="+savePodAndBotJS,
		"ACCOUNT_AND_ADMIN="+accountAndAdminJS,
		"NOTIFICATIONS="+notificationsJS,
		"TTS_PRON="+ttsPronJS,
		"LOGS_MODAL="+logsModalJS,
		"DESTROY_TMUX="+destroyTmuxJS,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Pinned Modal Footers UI VM test failed: %v\n%s", err, string(out))
	}
}

func TestScreenshotToastOpenAction(t *testing.T) {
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
	extractCSSRuleBody := func(selector string) string {
		t.Helper()
		idx := strings.Index(css, selector+" {")
		if idx < 0 {
			idx = strings.Index(css, selector+"{")
		}
		if idx < 0 {
			t.Fatalf("styles.css missing CSS rule %q", selector)
		}
		openBrace := strings.Index(css[idx:], "{")
		closeBrace := strings.Index(css[idx+openBrace:], "}")
		if openBrace < 0 || closeBrace < 0 {
			t.Fatalf("styles.css malformed CSS rule %q", selector)
		}
		return css[idx+openBrace+1 : idx+openBrace+closeBrace]
	}

	toastRootRule := extractCSSRuleBody("\n.toast-root")
	if !strings.Contains(toastRootRule, "pointer-events: none;") {
		t.Fatalf(".toast-root must keep pointer-events: none;:\n%s", toastRootRule)
	}
	plainToastRule := extractCSSRuleBody("\n.toast")
	if strings.Contains(plainToastRule, "pointer-events: auto;") {
		t.Fatalf("plain .toast must remain pass-through (no pointer-events: auto):\n%s", plainToastRule)
	}
	actionableRule := extractCSSRuleBody("\n.toast.toast-actionable")
	for _, prop := range []string{"pointer-events: auto;", "cursor: pointer;"} {
		if !strings.Contains(actionableRule, prop) {
			t.Fatalf(".toast.toast-actionable missing %q:\n%s", prop, actionableRule)
		}
	}
	btnCompactRule := extractCSSRuleBody("\n.btn.small.toast-action-btn")
	for _, prop := range []string{"padding: 1px 8px;", "font-size: 11px;"} {
		if !strings.Contains(btnCompactRule, prop) {
			t.Fatalf(".btn.small.toast-action-btn missing %q:\n%s", prop, btnCompactRule)
		}
	}
	btnHoverRule := extractCSSRuleBody("\n.btn.toast-action-btn:hover")
	if !strings.Contains(btnHoverRule, "border-color: var(--accent);") {
		t.Fatalf(".btn.toast-action-btn:hover missing hover feedback:\n%s", btnHoverRule)
	}
	btnFocusRule := extractCSSRuleBody("\n.btn.toast-action-btn:focus-visible")
	if !strings.Contains(btnFocusRule, "outline: 2px solid var(--accent);") {
		t.Fatalf(".btn.toast-action-btn:focus-visible missing focus ring:\n%s", btnFocusRule)
	}

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for screenshot toast UI VM test")
	}

	appJS := getAsset("/app.js")
	sliceSection := func(startMarker, endMarker string) string {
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

	chatTilesJS := tilesScriptForVM(t)
	visibleTilesJS := sliceSection("function getVisibleTileLeaves()", "function isMultiTileActive()")
	botLookupJS := sliceSection("function isTaskBot(b)", "function getThread(botId)")
	followJS := sliceSection("function tileFollowPodId()", "// Re-points tool tiles")
	tilingJS := sliceSection("// 1c. Right Sidebar Singleton Tiling", "function computeChatTilingCollapsed()")
	toastJS := sliceSection("function toast(msg, kind = \"\", opts = null)", "// ---------------------------------------------------------------------------\n// Time / text helpers")
	anchorJS := sliceSection("function normalizeAnchorInput(raw)", "function findHeadingByAnchor(container, rawAnchor)")
	wsStateJS := sliceSection("function getWsState(podId)", "function cancelWorkspaceAutoRefresh(ws)")
	pathJS := sliceSection("function parentDir(p)", "function loadPersistedOpenDirsMap()")
	openTargetJS := sliceSection("function ensureWorkspaceToolOpen(tool, opts = {})", "function openWorkspaceDirectory(podId, dirPath, opts = {})")
	treeFetchJS := sliceSection("async function fetchWorkspaceDir(podId, dirPath)", "async function toggleWorkspaceFolder(podId, dirPath)")
	loadFileJS := sliceSection("async function loadWorkspaceFile(view, filePath, opts = {})", "// ---- Debounced event-driven workspace auto-refresh")
	notifyJS := sliceSection("function notifyPodPreviewScreenshotSaved(podId, savedPath, width, height)", "function drawPodPreviewFrameSource(pv, source, frameW, frameH)")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

function makeNode(tag) {
  const node = {
    tagName: String(tag || "div").toUpperCase(),
    className: "",
    type: "",
    textContent: "",
    title: "",
    children: [],
    parentNode: null,
    listeners: new Map(),
    appendChild(child) {
      child.parentNode = this;
      this.children.push(child);
      return child;
    },
    removeChild(child) {
      const idx = this.children.indexOf(child);
      if (idx >= 0) this.children.splice(idx, 1);
      child.parentNode = null;
      return child;
    },
    remove() {
      if (this.parentNode) this.parentNode.removeChild(this);
    },
    addEventListener(type, fn) {
      if (!this.listeners.has(type)) this.listeners.set(type, []);
      this.listeners.get(type).push(fn);
    },
    dispatchClick() {
      let stopped = false;
      const ev = {
        target: this,
        stopPropagation() { stopped = true; },
      };
      let cur = this;
      while (cur) {
        const fns = cur.listeners.get("click") || [];
        for (const fn of [...fns]) fn(ev);
        if (stopped) break;
        cur = cur.parentNode;
      }
    },
  };
  return node;
}

function deferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}

const toastRoot = makeNode("div");
const store = new Map();
const timers = new Map();
let nextTimer = 1;
const apiCalls = [];
const selectBotCalls = [];
const renderCalls = [];
const pendingTargetConsumed = [];

const task1b = { id: "task-1b", kind: "task", parent_bot_id: "bot-1b", pod_id: "pod-1", archived: false };
const pod1 = {
  id: "pod-1",
  locked: false,
  bots: [
    { id: "bot-1a", pod_id: "pod-1", archived: false, tasks: [] },
    { id: "bot-1b", pod_id: "pod-1", archived: false, tasks: [task1b] },
    { id: "bot-1-arch", pod_id: "pod-1", archived: true, tasks: [] },
  ],
};
const pod2 = {
  id: "pod-2",
  locked: false,
  bots: [{ id: "bot-2a", pod_id: "pod-2", archived: false, tasks: [] }],
};

let fsListings = new Map();
let fsFiles = new Map();
let customApiHandler = null;

// What syncFilesTiles does for each Files tile in the page.
function simulateSyncWorkspacePane() {
  for (const leaf of sandbox.collectToolTileLeaves(sandbox.state.tileRoot, "files")) {
    const podId = sandbox.toolTilePodId(leaf);
    const pod = sandbox.state.pods.find((p) => p.id === podId);
    if (!pod || sandbox.isPodLocked(pod)) continue;
    const ws = sandbox.getFilesView(leaf.id, podId);
    if (ws.pendingTarget) {
      const t = ws.pendingTarget;
      ws.pendingTarget = null;
      pendingTargetConsumed.push({ podId, path: t.path });
      sandbox.openWorkspaceTarget(podId, t.path, { isDir: t.isDir, reveal: true, view: ws });
      continue;
    }
    if (!ws.hydratedTree && !ws.hydratingTree) void sandbox.hydrateWorkspaceTree(podId);
  }
}

const sandbox = {
  CHAT_TILE_RATIO_MIN: 0.15,
  CHAT_TILE_RATIO_MAX: 0.85,
  WS_TILE_LAYOUT_KEY: "ratchet.wsTileLayout",
  WS_TILE_RATIO_MIN: 0.15,
  WS_TILE_RATIO_MAX: 0.85,
  WS_TILE_WIDE_SPLIT_MIN_PX: 720,
  WORKSPACE_AUTOREFRESH_DEBOUNCE_MS: 250,
  tileNodeSeq: 0,
  wsTileNodeSeq: 0,
  document: {
    createElement: (tag) => makeNode(tag),
  },
  state: {
    pods: [pod1, pod2],
    selectedBotId: "bot-1a",
    selectedLockedPodId: null,
    tileRoot: { type: "leaf", id: "tile-1", botId: "bot-1a", podId: "pod-1" },
    focusedTileId: "tile-1",
    tileCollapsed: false,
    workspaceByPod: new Map(),
    filesViews: new Map(),
    focusedToolTileId: "",
    podPreviewEnabled: true,
    podPreviewCdpEnabled: true,
    workspaceSplitPx: null,
  },
  $: (sel) => (sel === "#toast-root" ? toastRoot : null),
  storageGet: (k) => (store.has(k) ? store.get(k) : null),
  storageSet: (k, v) => { store.set(k, String(v)); },
  storageRemove: (k) => { store.delete(k); },
  isPodLocked: (p) => Boolean(p && p.locked),
  activePodBots: (p) => (p && Array.isArray(p.bots) ? p.bots.filter((b) => !b.archived) : []),
  loadPersistedOpenDirsForPod: () => [],
  clampWorkspaceGalleryZoom: (n) => n || 168,
  selectBot: (botId) => {
    selectBotCalls.push(botId);
    const bot = sandbox.findBot(botId);
    const pod = bot ? sandbox.findPodForBot(botId) : null;
    const podId = pod ? pod.id : "";
    const res = sandbox.selectBotInTileTree(sandbox.state.tileRoot, sandbox.state.focusedTileId, botId, podId);
    sandbox.state.tileRoot = res.root;
    sandbox.state.focusedTileId = res.focusedTileId;
    sandbox.state.selectedBotId = botId;
    sandbox.state.selectedLockedPodId = null;
    simulateSyncWorkspacePane();
  },
  isNarrowWorkspace: () => false,
  // The grid: a Files tile is placed with the real tile model.
  placeCalls: [],
  placeToolTileBeside: (anchorId, kind, podId) => {
    sandbox.placeCalls.push([anchorId, kind, podId]);
    const res = sandbox.applyToolTileDrop(sandbox.state.tileRoot, sandbox.state.focusedTileId, anchorId || sandbox.state.focusedTileId, "right", { kind, podId });
    if (!res.changed) return "";
    sandbox.state.tileRoot = res.root;
    sandbox.state.focusedToolTileId = res.toolTileId;
    return res.toolTileId;
  },
  revealCalls: [],
  revealToolTile: (id) => { sandbox.revealCalls.push(id); },
  isNarrowShownFilesView: () => false,
  persistOpenDirsForPod: () => {},
  cancelWorkspaceAutoRefresh: (ws) => {
    if (!ws) return;
    if (ws.autoRefreshTimer) {
      sandbox.clearTimeout(ws.autoRefreshTimer);
      ws.autoRefreshTimer = 0;
    }
    ws.autoRefreshWildcard = false;
    if (ws.autoRefreshPaths) ws.autoRefreshPaths.clear();
  },
  pruneOpenDir: (ws, dirPath) => { ws.openDirs.delete(dirPath); ws.dirEntries.delete(dirPath); },
  applyWorkspaceLayout: () => {},
  syncWorkspacePane: () => { simulateSyncWorkspacePane(); },
  syncResponsiveChatTiling: () => {},
  updateThreadHead: () => {},
  renderWorkspacePaneIfVisible: (podId) => { renderCalls.push({ kind: "pane", podId }); },
  renderWorkspaceTreeIfVisible: (podId) => { renderCalls.push({ kind: "tree", podId }); },
  renderWorkspaceAfterMutation: (podId) => { renderCalls.push({ kind: "mutation", podId }); },
  isWorkspaceFilesVisibleForPod: (podId) => {
    const p = sandbox.selectedPod();
    return Boolean(p && p.id === podId);
  },
  workspacePreviewUnchanged: () => false,
  applyViewerRetargetInPlace: () => false,
  pushMobileBackLayer: () => {},
  popMobileWsLayers: () => {},
  setTimeout: (fn) => { const id = nextTimer++; timers.set(id, fn); return id; },
  clearTimeout: (id) => { timers.delete(id); },
  api: async (url) => {
    apiCalls.push(url);
    if (customApiHandler) {
      const handled = customApiHandler(url);
      if (handled !== undefined) return handled;
    }
    const listMatch = url.match(/^\/api\/pods\/([^/]+)\/workspace\/list\?path=(.+)$/);
    if (listMatch) {
      const podId = decodeURIComponent(listMatch[1]);
      const dir = decodeURIComponent(listMatch[2]);
      const entries = fsListings.get(podId + ":" + dir) || [];
      return { entries };
    }
    const viewMatch = url.match(/^\/api\/pods\/([^/]+)\/workspace\/view\?path=(.+)$/);
    if (viewMatch) {
      const podId = decodeURIComponent(viewMatch[1]);
      const filePath = decodeURIComponent(viewMatch[2]);
      const file = fsFiles.get(podId + ":" + filePath);
      if (!file) throw new Error("404 not found");
      return file;
    }
    throw new Error("unexpected api call: " + url);
  },
};

vm.createContext(sandbox);
for (const envKey of [
  "CHAT_TILES_JS",
  "VISIBLE_TILES_JS",
  "BOT_LOOKUP_JS",
  "FOLLOW_JS",
  "TILING_JS",
  "TOAST_JS",
  "ANCHOR_JS",
  "WS_STATE_JS",
  "PATH_JS",
  "OPEN_TARGET_JS",
  "TREE_FETCH_JS",
  "LOAD_FILE_JS",
  "NOTIFY_JS",
]) {
  vm.runInContext(process.env[envKey], sandbox);
}

// Wrap openWorkspaceTarget to verify exact invocation count without altering behavior.
let openTargetCount = 0;
const realOpenWorkspaceTarget = sandbox.openWorkspaceTarget;
sandbox.openWorkspaceTarget = function (...args) {
  openTargetCount += 1;
  return realOpenWorkspaceTarget.apply(this, args);
};

async function flushMicrotasks() {
  for (let i = 0; i < 8; i++) await new Promise((r) => setImmediate(r));
}

(async () => {
  // 1. No Files tile -> click Open on screenshot toast:
  //    invokes openWorkspaceTarget exactly once (even with bubbling + rapid second click),
  //    removes toast, clears its timer, adds a Files tile pinned to the Pod beside the
  //    focused chat (which stays focused), loads dir + PNG there.
  const shot1 = "/workspace/screenshots/3000-390x844-1.png";
  fsListings.set("pod-1:/workspace", [{ path: "/workspace/screenshots", name: "screenshots", is_dir: true }]);
  fsListings.set("pod-1:/workspace/screenshots", [{ path: shot1, name: "3000-390x844-1.png", is_dir: false, size: 4200 }]);
  fsFiles.set("pod-1:" + shot1, { path: shot1, name: "3000-390x844-1.png", kind: "image", mime: "image/png", total_size: 4200 });

  vm.runInContext('notifyPodPreviewScreenshotSaved("pod-1", "/workspace/screenshots/3000-390x844-1.png", 390, 844)', sandbox);
  assert.equal(toastRoot.children.length, 1, "actionable toast appended to #toast-root");
  const toastEl1 = toastRoot.children[0];
  assert.ok(toastEl1.className.includes("toast-actionable"), "toast has toast-actionable class");
  assert.equal(toastEl1.children.length, 2, "toast has label and Open button");
  assert.equal(toastEl1.children[0].textContent, "Saved screenshot: 3000-390x844-1.png (390x844)");
  const openBtn1 = toastEl1.children[1];
  assert.equal(openBtn1.textContent, "Open");
  assert.ok(openBtn1.className.includes("toast-action-btn"));
  assert.equal(timers.size, 1, "dismiss timer scheduled");

  // Click button (bubbles unless stopPropagation), then also click toastEl directly:
  openBtn1.dispatchClick();
  toastEl1.dispatchClick();
  await flushMicrotasks();

  assert.equal(openTargetCount, 1, "openWorkspaceTarget must run exactly once");
  assert.equal(toastRoot.children.length, 0, "toast removed on Open click");
  assert.equal(timers.size, 0, "dismiss timer cleared on Open click");
  assert.equal(sandbox.placeCalls.length, 1, "one Files tile added");
  assert.deepEqual([...sandbox.placeCalls[0]], ["", "files", "pod-1"], "beside the focused tile, for the screenshot's Pod");
  const filesLeaf = sandbox.collectToolTileLeaves(sandbox.state.tileRoot, "files")[0];
  assert.ok(filesLeaf && filesLeaf.podId === "pod-1" && !filesLeaf.follow, "pinned to the Pod");
  assert.equal(sandbox.state.selectedBotId, "bot-1a", "the focused chat stays");
  assert.deepEqual([...sandbox.revealCalls], [filesLeaf.id], "the tile comes into view");
  const ws1 = sandbox.getFilesView(filesLeaf.id, "pod-1");
  assert.equal(ws1.hydratedTree, true);
  assert.equal(ws1.openDirs.has("/workspace/screenshots"), true);
  assert.equal(ws1.dirEntries.get("/workspace/screenshots").some((e) => e.path === shot1), true);
  assert.equal(ws1.filePath, shot1);
  assert.equal(ws1.file && ws1.file.path, shot1);
  assert.equal(ws1._revealPath, shot1);

  // 2. Stale cached /workspace/screenshots (already hydrated before 2nd screenshot):
  //    clicking Open MUST force-refresh /workspace/screenshots so new PNG appears in tree.
  const shot2 = "/workspace/screenshots/3000-390x844-2.png";
  fsListings.set("pod-1:/workspace/screenshots", [
    { path: shot1, name: "3000-390x844-1.png", is_dir: false, size: 4200 },
    { path: shot2, name: "3000-390x844-2.png", is_dir: false, size: 5100 },
  ]);
  fsFiles.set("pod-1:" + shot2, { path: shot2, name: "3000-390x844-2.png", kind: "image", mime: "image/png", total_size: 5100 });
  apiCalls.length = 0;

  vm.runInContext('notifyPodPreviewScreenshotSaved("pod-1", "/workspace/screenshots/3000-390x844-2.png", 390, 844)', sandbox);
  toastRoot.children[0].children[1].dispatchClick();
  await flushMicrotasks();

  assert.equal(openTargetCount, 2);
  assert.equal(sandbox.placeCalls.length, 1, "the Pod's Files tile is reused");
  assert.ok(
    apiCalls.some((u) => u === "/api/pods/pod-1/workspace/list?path=%2Fworkspace%2Fscreenshots"),
    "stale cached /workspace/screenshots must be force-refreshed"
  );
  assert.equal(ws1.dirEntries.get("/workspace/screenshots").some((e) => e.path === shot2), true);
  assert.equal(ws1.filePath, shot2);
  assert.equal(ws1.file && ws1.file.path, shot2);

  // 3. Previously hydrated /workspace that did NOT yet contain /workspace/screenshots:
  //    clicking Open MUST refresh both /workspace and /workspace/screenshots!
  ws1.dirEntries.clear();
  ws1.openDirs.clear();
  ws1.hydratedTree = true;
  ws1.dirEntries.set("/workspace", [{ path: "/workspace/README.md", name: "README.md", is_dir: false }]);
  const shot3 = "/workspace/screenshots/first-ever.png";
  fsListings.set("pod-1:/workspace", [
    { path: "/workspace/README.md", name: "README.md", is_dir: false },
    { path: "/workspace/screenshots", name: "screenshots", is_dir: true },
  ]);
  fsListings.set("pod-1:/workspace/screenshots", [{ path: shot3, name: "first-ever.png", is_dir: false, size: 3333 }]);
  fsFiles.set("pod-1:" + shot3, { path: shot3, name: "first-ever.png", kind: "image", mime: "image/png", total_size: 3333 });
  apiCalls.length = 0;

  vm.runInContext('notifyPodPreviewScreenshotSaved("pod-1", "/workspace/screenshots/first-ever.png", 800, 600)', sandbox);
  toastRoot.children[0].children[1].dispatchClick();
  await flushMicrotasks();

  assert.ok(
    apiCalls.some((u) => u === "/api/pods/pod-1/workspace/list?path=%2Fworkspace"),
    "/workspace must be refreshed when /workspace/screenshots was not cached yet"
  );
  assert.ok(
    apiCalls.some((u) => u === "/api/pods/pod-1/workspace/list?path=%2Fworkspace%2Fscreenshots"),
    "/workspace/screenshots must be fetched"
  );
  assert.equal(ws1.dirEntries.get("/workspace").some((e) => e.path === "/workspace/screenshots"), true);
  assert.equal(ws1.dirEntries.get("/workspace/screenshots").some((e) => e.path === shot3), true);
  assert.equal(ws1.file && ws1.file.path, shot3);

  // 4. Another Pod's chat focused: Open neither selects a bot nor moves a chat;
  //    the screenshot opens in pod-1's Files tile. A Files tile following the
  //    focused chat (pod-2) is not pod-1's, and one pinned to pod-1 wins over it.
  const followLeaf = { type: "leaf", id: "files-follow", kind: "files", podId: "pod-2", follow: true };
  sandbox.state.tileRoot = {
    type: "split",
    id: "split-1",
    dir: "horizontal",
    ratio: 0.5,
    a: { type: "split", id: "split-0", dir: "vertical", ratio: 0.5, a: { type: "leaf", id: "tile-1", botId: "bot-1b", podId: "pod-1" }, b: followLeaf },
    b: { type: "split", id: "split-2", dir: "vertical", ratio: 0.5, a: { type: "leaf", id: "tile-2", botId: "bot-2a", podId: "pod-2" }, b: filesLeaf },
  };
  sandbox.state.focusedTileId = "tile-2";
  sandbox.state.selectedBotId = "bot-2a";
  sandbox.state.focusedToolTileId = "files-follow";
  selectBotCalls.length = 0;
  sandbox.placeCalls.length = 0;
  apiCalls.length = 0;

  vm.runInContext('notifyPodPreviewScreenshotSaved("pod-1", "/workspace/screenshots/first-ever.png", 800, 600)', sandbox);
  toastRoot.children[0].children[1].dispatchClick();
  await flushMicrotasks();

  assert.deepEqual(selectBotCalls, [], "no bot is selected to open a file");
  assert.equal(sandbox.state.focusedTileId, "tile-2");
  assert.equal(sandbox.state.selectedBotId, "bot-2a");
  assert.equal(sandbox.placeCalls.length, 0, "pod-1's pinned Files tile is used");
  assert.equal(ws1.filePath, shot3);
  assert.equal(sandbox.getFilesView("files-follow", "pod-2").filePath, "", "the pod-2 tile is untouched");
  assert.ok(apiCalls.some((u) => u === "/api/pods/pod-1/workspace/view?path=%2Fworkspace%2Fscreenshots%2Ffirst-ever.png"));
  sandbox.state.focusedToolTileId = "";

  // 5. Clearing ws.pendingTarget before opening (Finding #3):
  //    Also verify unhydrated pod-1 starts ONE fresh hydrate without duplicate dir fetch.
  ws1.dirEntries.clear();
  ws1.openDirs.clear();
  ws1.hydratedTree = false;
  ws1.hydratingTree = false;
  ws1.pendingTarget = { path: "/workspace/stale-show-file.txt", startLine: 0, endLine: 0, anchor: "", isDir: false };
  pendingTargetConsumed.length = 0;
  apiCalls.length = 0;

  vm.runInContext('notifyPodPreviewScreenshotSaved("pod-1", "/workspace/screenshots/first-ever.png", 800, 600)', sandbox);
  toastRoot.children[0].children[1].dispatchClick();
  await flushMicrotasks();

  simulateSyncWorkspacePane();
  assert.equal(pendingTargetConsumed.length, 0, "stale ws.pendingTarget must be cleared before the tile syncs");
  assert.equal(ws1.pendingTarget, null);
  assert.equal(ws1.filePath, shot3, "screenshot file opened without being clobbered by pendingTarget");
  assert.equal(
    apiCalls.filter((u) => u === "/api/pods/pod-1/workspace/list?path=%2Fworkspace%2Fscreenshots").length,
    1,
    "an unhydrated Pod must fetch /workspace/screenshots exactly once (no duplicate concurrent fetch)"
  );

  // Also clear ws.pendingTarget on a second Open:
  ws1.pendingTarget = { path: "/workspace/stale-same-pod.txt", startLine: 0, endLine: 0, anchor: "", isDir: false };
  vm.runInContext('notifyPodPreviewScreenshotSaved("pod-1", "/workspace/screenshots/first-ever.png", 800, 600)', sandbox);
  toastRoot.children[0].children[1].dispatchClick();
  await flushMicrotasks();
  assert.equal(ws1.pendingTarget, null, "same-Pod Open must also clear ws.pendingTarget");
  simulateSyncWorkspacePane();
  assert.equal(pendingTargetConsumed.length, 0, "subsequent syncWorkspacePane must not clobber screenshot");

  // 6a. Mid-flight hydrateWorkspaceTree + queued { force: true } without duplicate overlapping fetches (Finding #1):
  ws1.dirEntries.clear();
  ws1.openDirs.clear();
  ws1.hydratedTree = false;
  ws1.hydratingTree = false;
  const oldRootDef = deferred();
  const freshRootDef = deferred();
  const freshShotDirDef = deferred();
  const raceShot1 = "/workspace/screenshots/race-1.png";
  fsFiles.set("pod-1:" + raceShot1, { path: raceShot1, name: "race-1.png", kind: "image", mime: "image/png", total_size: 1111 });

  let rootFetchCount = 0;
  let shotDirFetchCount = 0;
  customApiHandler = (url) => {
    if (url === "/api/pods/pod-1/workspace/list?path=%2Fworkspace") {
      rootFetchCount += 1;
      return rootFetchCount === 1 ? oldRootDef.promise : freshRootDef.promise;
    }
    if (url === "/api/pods/pod-1/workspace/list?path=%2Fworkspace%2Fscreenshots") {
      shotDirFetchCount += 1;
      return freshShotDirDef.promise;
    }
    return undefined;
  };

  // Older pre-screenshot hydrate starts first:
  const oldHydrateP = sandbox.hydrateWorkspaceTree("pod-1");
  assert.equal(ws1.hydratingTree, true);
  assert.equal(rootFetchCount, 1);
  assert.equal(shotDirFetchCount, 0);

  // User clicks Open while older hydrate is still in flight:
  vm.runInContext('notifyPodPreviewScreenshotSaved("pod-1", "/workspace/screenshots/race-1.png", 640, 480)', sandbox);
  toastRoot.children[0].children[1].dispatchClick();
  await flushMicrotasks();

  assert.equal(rootFetchCount, 1, "must NOT fire duplicate overlapping /workspace fetch while hydrating");
  assert.equal(shotDirFetchCount, 0, "must NOT fire overlapping /workspace/screenshots fetch while hydrating");
  assert.equal(ws1._pendingForceHydrate, true, "forced hydrate queued until in-flight hydrate finishes");

  // Resolve older pre-screenshot hydrate (missing screenshots/) -> queued forced hydrate kicks off automatically:
  oldRootDef.resolve({ entries: [{ path: "/workspace/README.md", name: "README.md", is_dir: false }] });
  await flushMicrotasks();
  assert.equal(rootFetchCount, 2, "queued forced hydrate ran immediately after older hydrate settled");
  assert.equal(shotDirFetchCount, 1, "queued forced hydrate fetched /workspace/screenshots");

  freshRootDef.resolve({
    entries: [
      { path: "/workspace/README.md", name: "README.md", is_dir: false },
      { path: "/workspace/screenshots", name: "screenshots", is_dir: true },
    ],
  });
  freshShotDirDef.resolve({ entries: [{ path: raceShot1, name: "race-1.png", is_dir: false, size: 1111 }] });
  await oldHydrateP;
  await flushMicrotasks();

  assert.equal(ws1.hydratingTree, false);
  assert.equal(ws1.dirEntries.get("/workspace").some((e) => e.path === "/workspace/screenshots"), true);
  assert.equal(ws1.dirEntries.get("/workspace/screenshots").some((e) => e.path === raceShot1), true);

  // 6b. Mid-flight ensureWorkspaceDir + queued { force: true } without duplicate overlapping fetches:
  const oldDirDef = deferred();
  const freshDirDef = deferred();
  const raceShot2 = "/workspace/screenshots/race-2.png";
  fsFiles.set("pod-1:" + raceShot2, { path: raceShot2, name: "race-2.png", kind: "image", mime: "image/png", total_size: 2222 });
  let dirFetchCount = 0;
  customApiHandler = (url) => {
    if (url === "/api/pods/pod-1/workspace/list?path=%2Fworkspace%2Fscreenshots") {
      dirFetchCount += 1;
      return dirFetchCount === 1 ? oldDirDef.promise : freshDirDef.promise;
    }
    return undefined;
  };

  const oldDirP = sandbox.ensureWorkspaceDir("pod-1", "/workspace/screenshots", { force: true });
  assert.equal(dirFetchCount, 1);
  assert.equal(ws1.loadingDirs.has("/workspace/screenshots"), true);

  // Click Open on race-2.png while older dir fetch is still in flight:
  vm.runInContext('notifyPodPreviewScreenshotSaved("pod-1", "/workspace/screenshots/race-2.png", 640, 480)', sandbox);
  toastRoot.children[0].children[1].dispatchClick();
  await flushMicrotasks();

  assert.equal(dirFetchCount, 1, "must NOT overlap two concurrent ensureWorkspaceDir fetches for same dir");
  assert.equal(ws1._pendingForceDirs.has("/workspace/screenshots"), true, "forced dir refresh queued");

  oldDirDef.resolve({ entries: [{ path: raceShot1, name: "race-1.png", is_dir: false, size: 1111 }] });
  await oldDirP;
  await flushMicrotasks();
  assert.equal(dirFetchCount, 2, "queued forced dir refresh fired after in-flight fetch finished");

  freshDirDef.resolve({
    entries: [
      { path: raceShot1, name: "race-1.png", is_dir: false, size: 1111 },
      { path: raceShot2, name: "race-2.png", is_dir: false, size: 2222 },
    ],
  });
  await flushMicrotasks();
  assert.equal(ws1.dirEntries.get("/workspace/screenshots").some((e) => e.path === raceShot2), true);
  assert.equal(ws1.loadingDirs.has("/workspace/screenshots"), false);

  // 6c. Out-of-order stale response rejection via _dirReqSeq:
  const staleDirDef = deferred();
  const hydrateRootDef = deferred();
  const hydrateDirDef = deferred();
  let dirSeqCall = 0;
  customApiHandler = (url) => {
    if (url === "/api/pods/pod-1/workspace/list?path=%2Fworkspace%2Fscreenshots") {
      dirSeqCall += 1;
      return dirSeqCall === 1 ? staleDirDef.promise : hydrateDirDef.promise;
    }
    if (url === "/api/pods/pod-1/workspace/list?path=%2Fworkspace") {
      return hydrateRootDef.promise;
    }
    return undefined;
  };
  const staleP = sandbox.ensureWorkspaceDir("pod-1", "/workspace/screenshots", { force: true });
  const freshHydrateP = sandbox.hydrateWorkspaceTree("pod-1", { force: true });
  // Newer hydrate resolves FIRST with fresh.png:
  hydrateRootDef.resolve({ entries: [{ path: "/workspace/screenshots", name: "screenshots", is_dir: true }] });
  hydrateDirDef.resolve({ entries: [{ path: "/workspace/screenshots/fresh.png", name: "fresh.png", is_dir: false }] });
  await freshHydrateP;
  // Older ensureWorkspaceDir resolves SECOND with stale.png:
  staleDirDef.resolve({ entries: [{ path: "/workspace/screenshots/stale.png", name: "stale.png", is_dir: false }] });
  await staleP;
  await flushMicrotasks();

  assert.deepEqual(
    [...ws1.dirEntries.get("/workspace/screenshots").map((e) => e.name)],
    ["fresh.png"],
    "stale out-of-order response must never overwrite newer dirEntries"
  );

  // 6d. Post-lock write guard across hydrateWorkspaceTree, ensureWorkspaceDir, and loadWorkspaceFile (try + catch):
  const lockHydrateRoot = deferred();
  const lockHydrateDir = deferred();
  const lockSingleDir = deferred();
  const lockFileFail = deferred();
  customApiHandler = (url) => {
    if (url === "/api/pods/pod-1/workspace/list?path=%2Fworkspace") return lockHydrateRoot.promise;
    if (url === "/api/pods/pod-1/workspace/list?path=%2Fworkspace%2Fscreenshots") return lockHydrateDir.promise;
    if (url === "/api/pods/pod-1/workspace/list?path=%2Fworkspace%2Fprivate") return lockSingleDir.promise;
    if (url.startsWith("/api/pods/pod-1/workspace/view?")) return lockFileFail.promise;
    return undefined;
  };
  const lockHP = sandbox.hydrateWorkspaceTree("pod-1", { force: true });
  const lockDP = sandbox.ensureWorkspaceDir("pod-1", "/workspace/private", { force: true });
  const lockFP = sandbox.loadWorkspaceFile(ws1, "/workspace/screenshots/secret.png", { forceReload: true });

  // Simulate Pod locking while all three are in flight:
  pod1.locked = true;
  ws1.dirEntries.clear();
  ws1.dirErrors.clear();
  ws1.loadingDirs.clear();
  ws1._dirReqSeq.clear();
  ws1._pendingForceHydrate = false;
  ws1._pendingForceDirs.clear();
  ws1.hydratedTree = false;
  ws1.hydratingTree = false;
  ws1.filePath = "";
  ws1.file = null;
  ws1.fileError = "";
  ws1.locked = true;

  lockHydrateRoot.resolve({ entries: [{ path: "/workspace/secret", name: "secret", is_dir: true }] });
  lockHydrateDir.resolve({ entries: [{ path: "/workspace/screenshots/secret.png", name: "secret.png", is_dir: false }] });
  lockSingleDir.resolve({ entries: [{ path: "/workspace/private/keys.txt", name: "keys.txt", is_dir: false }] });
  lockFileFail.reject(new Error("400 directory"));
  await lockHP;
  await lockDP;
  await lockFP;
  await flushMicrotasks();

  assert.equal(ws1.dirEntries.size, 0, "post-lock hydrate/ensureDir responses must not write plaintext dirEntries");
  assert.equal(ws1.hydratedTree, false, "post-lock hydrate must not mark hydratedTree=true");
  assert.equal(ws1.file, null, "post-lock file load must not write file");
  assert.equal(ws1.fileError, "", "post-lock file error must not write fileError");

  // 7. Pod locked before clicking Open -> warns cleanly without fetching workspace API:
  customApiHandler = null;
  apiCalls.length = 0;
  vm.runInContext('notifyPodPreviewScreenshotSaved("pod-1", "/workspace/screenshots/first-ever.png", 800, 600)', sandbox);
  toastRoot.children[0].children[1].dispatchClick();
  await flushMicrotasks();

  assert.equal(apiCalls.length, 0, "locked Pod must not trigger workspace API calls");
  assert.equal(toastRoot.children.length, 1, "locked Pod shows warning toast");
  assert.ok(toastRoot.children[0].textContent.includes("Unlock this Pod"));
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`

	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(
		os.Environ(),
		"CHAT_TILES_JS="+chatTilesJS,
		"VISIBLE_TILES_JS="+visibleTilesJS,
		"BOT_LOOKUP_JS="+botLookupJS,
		"FOLLOW_JS="+followJS,
		"TILING_JS="+tilingJS,
		"TOAST_JS="+toastJS,
		"ANCHOR_JS="+anchorJS,
		"WS_STATE_JS="+wsStateJS,
		"PATH_JS="+pathJS,
		"OPEN_TARGET_JS="+openTargetJS,
		"TREE_FETCH_JS="+treeFetchJS,
		"LOAD_FILE_JS="+loadFileJS,
		"NOTIFY_JS="+notifyJS,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Screenshot toast Open action UI VM test failed: %v\n%s", err, string(out))
	}
}

func TestWorkspaceLayoutMoveBeforePreservesPreviewState(t *testing.T) {
	h := Handler()
	req := httptest.NewRequest(http.MethodGet, "/app.js", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js: status = %d", rec.Code)
	}
	appJS := rec.Body.String()

	if !strings.Contains(appJS, "function moveDOMNodePreservingState(targetParent, node)") {
		t.Fatal("app.js missing moveDOMNodePreservingState helper")
	}

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for workspace moveBefore VM test")
	}

	sliceSection := func(startMarker, endMarker string) string {
		t.Helper()
		s := strings.Index(appJS, startMarker)
		if s < 0 {
			t.Fatalf("missing start marker %q", startMarker)
		}
		e := strings.Index(appJS[s:], endMarker)
		if e <= 0 {
			t.Fatalf("missing end marker %q after %q", endMarker, startMarker)
		}
		return appJS[s : s+e]
	}

	section1c := sliceSection("// 1c. Right Sidebar Singleton Tiling", "function computeChatTilingCollapsed()")
	wsDomSection := sliceSection("const wsTileElsByPane = new WeakMap();", "function applyWorkspaceSplit(pane)")
	section9c := sliceSection("// 9c. Pod Preview", "function observeTerminalResize(ctrl)")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

function makeClassList(initial = []) {
  const set = new Set(initial.filter(Boolean));
  return {
    add(...xs) { xs.forEach((x) => x && set.add(x)); },
    remove(...xs) { xs.forEach((x) => set.delete(x)); },
    toggle(x, force) {
      const on = force === undefined ? !set.has(x) : Boolean(force);
      if (on) set.add(x);
      else set.delete(x);
      return on;
    },
    contains(x) { return set.has(x); },
    replaceAll(cls) {
      set.clear();
      String(cls || "").split(/\s+/).filter(Boolean).forEach((c) => set.add(c));
    },
    toString() { return [...set].join(" "); },
  };
}

let moveBeforeMode = "enabled"; // "enabled" | "absent" | "throw"
const hostEvents = [];

class MockNode {
  constructor(tagName, ownerDoc) {
    this.tagName = String(tagName || "DIV").toUpperCase();
    this.ownerDocument = ownerDoc;
    this.parentNode = null;
    this.parentElement = null;
    this.childNodes = [];
    this.id = "";
    this._classList = makeClassList();
    this.dataset = {};
    this.style = {};
    this.attrs = new Map();
    this.hidden = false;
    this._rawInnerHTML = "";
  }
  get className() {
    return this._classList.toString();
  }
  set className(v) {
    this._classList.replaceAll(v);
  }
  get classList() {
    return this._classList;
  }
  get children() {
    return this.childNodes;
  }
  get firstChild() {
    return this.childNodes[0] || null;
  }
  get isConnected() {
    let cur = this;
    while (cur) {
      if (cur === this.ownerDocument) return true;
      cur = cur.parentNode;
    }
    return false;
  }
  contains(other) {
    let cur = other;
    while (cur) {
      if (cur === this) return true;
      cur = cur.parentNode;
    }
    return false;
  }
  setAttribute(k, v) {
    this.attrs.set(k, String(v));
    if (k === "id") this.id = String(v);
    if (k === "hidden") this.hidden = true;
  }
  getAttribute(k) {
    if (k === "id" && this.id) return this.id;
    return this.attrs.has(k) ? this.attrs.get(k) : null;
  }
  removeChild(child) {
    const idx = this.childNodes.indexOf(child);
    if (idx < 0) throw new Error("NotFoundError: child not in parent");
    if (child.id === "ws-pod-preview-host") {
      hostEvents.push({ op: "removeChild", fromId: this.id || this.className });
    }
    this.childNodes.splice(idx, 1);
    child.parentNode = null;
    child.parentElement = null;
    return child;
  }
  appendChild(child) {
    const prevParent = child.parentNode;
    const prevConnected = child.isConnected;
    if (child.id === "ws-pod-preview-host") {
      hostEvents.push({
        op: "appendChild",
        targetId: this.id || this.className,
        targetConnected: this.isConnected,
        oldParentConnected: Boolean(prevParent && prevParent.isConnected),
        prevConnected,
      });
    }
    if (prevParent) {
      const idx = prevParent.childNodes.indexOf(child);
      if (idx >= 0) prevParent.childNodes.splice(idx, 1);
    }
    child.parentNode = this;
    child.parentElement = this === this.ownerDocument ? null : this;
    this.childNodes.push(child);
    return child;
  }
  get innerHTML() {
    return this._rawInnerHTML;
  }
  set innerHTML(html) {
    this._rawInnerHTML = String(html || "");
    this.childNodes = [];
    // Parse ensureWorkspacePaneDOM & createWsTileEl templates into real MockNodes.
    if (this._rawInnerHTML.includes('id="ws-tile-root"')) {
      const switcher = new MockNode("div", this.ownerDocument);
      switcher.id = "ws-top-switcher";
      switcher.className = "ws-top-switcher";
      const tileRoot = new MockNode("div", this.ownerDocument);
      tileRoot.id = "ws-tile-root";
      tileRoot.className = "ws-tile-root";
      const park = new MockNode("div", this.ownerDocument);
      park.id = "ws-tool-park";
      park.className = "ws-tool-park";
      park.hidden = true;
      for (const [id, cls] of [
        ["ws-files-host", "ws-files-host"],
        ["ws-terminal-host", "ws-terminal-host"],
        ["ws-pod-preview-host", "ws-pod-preview-host"],
      ]) {
        const h = new MockNode("div", this.ownerDocument);
        h.id = id;
        h.className = cls;
        h.hidden = true;
        park.appendChild(h);
      }
      this.appendChild(switcher);
      this.appendChild(tileRoot);
      this.appendChild(park);
    } else if (this._rawInnerHTML.includes('class="ws-tile-body"')) {
      const head = new MockNode("div", this.ownerDocument);
      head.className = "ws-tile-head";
      const statusSlot = new MockNode("span", this.ownerDocument);
      statusSlot.className = "ws-tile-status-slot";
      head.appendChild(statusSlot);
      const body = new MockNode("div", this.ownerDocument);
      body.className = "ws-tile-body";
      const ov = new MockNode("div", this.ownerDocument);
      ov.className = "ws-tile-drop-overlay";
      ov.hidden = true;
      this.appendChild(head);
      this.appendChild(body);
      this.appendChild(ov);
    }
  }
  matches(sel) {
    if (sel.startsWith("#")) return this.id === sel.slice(1);
    const splitMatch = sel.match(/^\.ws-tile-split\[data-ws-split-id="([^"]+)"\]$/);
    if (splitMatch) {
      return this.classList.contains("ws-tile-split") && this.dataset.wsSplitId === splitMatch[1];
    }
    if (sel.startsWith(".")) return this.classList.contains(sel.slice(1));
    return false;
  }
  querySelector(sel) {
    for (const child of this.childNodes) {
      if (child.matches(sel)) return child;
      const found = child.querySelector(sel);
      if (found) return found;
    }
    return null;
  }
}

Object.defineProperty(MockNode.prototype, "moveBefore", {
  configurable: true,
  get() {
    if (moveBeforeMode === "absent") return undefined;
    return function moveBefore(node, refNode) {
      if (moveBeforeMode === "throw") {
        throw new Error("HierarchyRequestError: simulated moveBefore rejection");
      }
      if (!this.isConnected || !node.isConnected) {
        throw new Error("HierarchyRequestError: moveBefore requires both nodes to be connected");
      }
      const oldParent = node.parentNode;
      const tileRoot = doc.querySelector("#ws-tile-root");
      if (node.id === "ws-pod-preview-host") {
        hostEvents.push({
          op: "moveBefore",
          refNode,
          oldParentId: oldParent ? (oldParent.id || oldParent.className) : "",
          newParentId: this.id || this.className,
          oldParentConnected: Boolean(oldParent && oldParent.isConnected),
          newParentConnected: Boolean(this.isConnected),
          oldParentInTileRoot: Boolean(tileRoot && oldParent && tileRoot.contains(oldParent)),
          newParentInTileRoot: Boolean(tileRoot && tileRoot.contains(this)),
          nodeConnected: Boolean(node.isConnected),
        });
      }
      if (oldParent) {
        const idx = oldParent.childNodes.indexOf(node);
        if (idx >= 0) oldParent.childNodes.splice(idx, 1);
      }
      node.parentNode = this;
      node.parentElement = this;
      if (refNode === null || refNode === undefined) {
        this.childNodes.push(node);
      } else {
        const rIdx = this.childNodes.indexOf(refNode);
        if (rIdx < 0) throw new Error("NotFoundError");
        this.childNodes.splice(rIdx, 0, node);
      }
    };
  },
});

const doc = new MockNode("#document", null);
doc.ownerDocument = doc;
doc.createElement = (tag) => new MockNode(tag, doc);
doc.body = new MockNode("body", doc);
doc.appendChild(doc.body);

const pane = new MockNode("aside", doc);
pane.id = "workspace-pane";
pane.clientWidth = 820;
doc.body.appendChild(pane);

const resizerEl = new MockNode("div", doc);
resizerEl.id = "workspace-resizer";
doc.body.appendChild(resizerEl);

const mainEl = new MockNode("main", doc);
mainEl.id = "main";
doc.body.appendChild(mainEl);

const store = new Map();
const podObj = { id: "pod-1", locked: false, vm_status: { tmux_active: true } };
let narrowMode = false;

const sandbox = {
  WS_TILE_LAYOUT_KEY: "ratchet.wsTileLayout",
  WS_TILE_RATIO_MIN: 0.15,
  WS_TILE_RATIO_MAX: 0.85,
  WS_TILE_WIDE_SPLIT_MIN_PX: 720,
  WS_VALID_TOOLS: ["files", "terminal", "preview"],
  wsTileNodeSeq: 0,
  document: doc,
  window: { innerWidth: 1440, addEventListener() {} },
  CSS: { escape: (s) => String(s) },
  requestAnimationFrame: () => {},
  state: {
    pods: [podObj],
    wsTileRoot: null,
    wsLastFocusedTool: "preview",
    podPreviewEnabled: true,
    podPreviewCdpEnabled: false,
    workspaceSplitPx: null,
    mobileActivePane: "chat",
  },
  $: (sel) => doc.querySelector(sel),
  esc: (s) => String(s ?? ""),
  escAttr: (s) => String(s ?? ""),
  storageGet: (k) => (store.has(k) ? store.get(k) : null),
  storageSet: (k, v) => { store.set(k, String(v)); },
  storageRemove: (k) => { store.delete(k); },
  isNarrowWorkspace: () => narrowMode,
  workspaceBreakpoint: () => (narrowMode ? "phone" : "wide"),
  selectedPod: () => podObj,
  selectedBot: () => null,
  updateThreadHead: () => {},
  syncWorkspacePane: () => {},
  syncResponsiveChatTiling: () => {},
  applyWorkspaceSplit: () => {},
  renderWsTopSwitcher: () => "<div>switcher</div>",
  syncFilesLayoutClasses: () => {},
  focusActiveTerminal: () => {},
  fitActiveTerminal: () => {},
  isPodLocked: (p) => Boolean(p && p.locked),
  toast: () => {},
  setInterval: () => 1,
  clearInterval: () => {},
  fetch: async () => ({ ok: true }),
  api: async (url) => {
    if (url.endsWith("/preview")) {
      return { enabled: true, domain: "preview.test", origin_template: "https://{port}-key.preview.test" };
    }
    if (url.endsWith("/preview/sessions")) {
      return { origin: "https://3000-key.preview.test", url: "https://3000-key.preview.test/__ratchet_preview/enter?t=tok&next=%2F" };
    }
    return {};
  },
};

vm.createContext(sandbox);
vm.runInContext(process.env.SECTION_1C, sandbox);
vm.runInContext(process.env.WS_DOM_SECTION, sandbox);
vm.runInContext(process.env.SECTION_9C, sandbox);

(async () => {
  // 1. Open Split(preview, terminal)
  vm.runInContext('openWsTool("preview")', sandbox);
  vm.runInContext('openWsTool("terminal")', sandbox);

  const tileRoot = doc.querySelector("#ws-tile-root");
  const toolPark = doc.querySelector("#ws-tool-park");
  const previewHost = doc.querySelector("#ws-pod-preview-host");
  const terminalHost = doc.querySelector("#ws-terminal-host");
  assert.ok(tileRoot && toolPark && previewHost && terminalHost);
  assert.equal(tileRoot.contains(previewHost), true);
  assert.equal(tileRoot.contains(terminalHost), true);
  assert.equal(previewHost.hidden, false);
  assert.equal(terminalHost.hidden, false);

  // 2. Topology change: Split(preview, terminal) -> close terminal -> Leaf(preview)
  hostEvents.length = 0;
  vm.runInContext('closeWsTool("terminal")', sandbox);

  assert.equal(hostEvents.length, 1, "preview host must be moved exactly once during Split -> Leaf collapse");
  assert.equal(hostEvents[0].op, "moveBefore", "moveBefore must be used instead of appendChild/detach");
  assert.equal(hostEvents[0].refNode, null);
  assert.equal(hostEvents[0].oldParentConnected, true, "old leaf body must still be connected when moveBefore runs");
  assert.equal(hostEvents[0].newParentConnected, true, "new leaf body must already be connected when moveBefore runs");
  assert.equal(hostEvents[0].oldParentInTileRoot, true, "old leaf body must still be inside #ws-tile-root when moveBefore runs");
  assert.equal(hostEvents[0].newParentInTileRoot, true, "new leaf body must already be inside #ws-tile-root when moveBefore runs");
  assert.equal(hostEvents[0].nodeConnected, true);
  assert.equal(
    hostEvents.some((e) => e.newParentId === "ws-tool-park" || e.targetId === "ws-tool-park"),
    false,
    "#ws-pod-preview-host must NEVER be parked in #ws-tool-park while remaining mounted"
  );
  assert.equal(tileRoot.childNodes.length, 1, "old split wrapper must be removed after live hosts move");
  assert.equal(tileRoot.childNodes[0].classList.contains("ws-tile"), true);
  assert.equal(tileRoot.contains(previewHost), true);
  assert.equal(previewHost.hidden, false);
  assert.equal(terminalHost.parentElement, toolPark, "closed terminal host must be parked in #ws-tool-park");
  assert.equal(terminalHost.hidden, true);

  // 3. Topology change: Leaf(preview) -> open files -> Split(preview, files), then swap -> Split(files, preview)
  hostEvents.length = 0;
  vm.runInContext('openWsTool("files")', sandbox);
  assert.equal(hostEvents.length, 1);
  assert.equal(hostEvents[0].op, "moveBefore");
  assert.equal(hostEvents[0].oldParentInTileRoot, true);
  assert.equal(hostEvents[0].newParentInTileRoot, true);
  assert.equal(tileRoot.childNodes.length, 1);

  hostEvents.length = 0;
  vm.runInContext('const res = applyWsTileDrop(state.wsTileRoot, "preview", "center", "files"); state.wsTileRoot = res.root; applyWorkspaceLayout();', sandbox);
  assert.equal(hostEvents.length, 1);
  assert.equal(hostEvents[0].op, "moveBefore");
  assert.equal(hostEvents[0].oldParentInTileRoot, true);
  assert.equal(hostEvents[0].newParentInTileRoot, true);
  assert.equal(tileRoot.contains(previewHost), true);

  // 3b. 3-tile nested split & collapse: Split(files, Split(preview, terminal)) -> close terminal -> Split(files, preview)
  hostEvents.length = 0;
  vm.runInContext('state.wsLastFocusedTool = "preview"; openWsTool("terminal");', sandbox);
  assert.equal(vm.runInContext("collectWsTileLeaves(state.wsTileRoot).length", sandbox), 3);
  assert.equal(hostEvents.length, 1);
  assert.equal(hostEvents[0].op, "moveBefore");
  assert.equal(hostEvents[0].oldParentInTileRoot, true);
  assert.equal(hostEvents[0].newParentInTileRoot, true);
  assert.equal(hostEvents.some((e) => e.newParentId === "ws-tool-park"), false);

  hostEvents.length = 0;
  vm.runInContext('closeWsTool("terminal")', sandbox);
  assert.equal(vm.runInContext("collectWsTileLeaves(state.wsTileRoot).length", sandbox), 2);
  assert.equal(hostEvents.length, 1, "3-tile nested collapse must move preview host once");
  assert.equal(hostEvents[0].op, "moveBefore");
  assert.equal(hostEvents[0].oldParentInTileRoot, true);
  assert.equal(hostEvents[0].newParentInTileRoot, true);
  assert.equal(hostEvents.some((e) => e.newParentId === "ws-tool-park"), false);
  assert.equal(tileRoot.contains(previewHost), true);
  assert.equal(terminalHost.parentElement, toolPark);

  // 3c. Narrow <-> Desktop transitions: a narrow window shows tool tiles one at
  //     a time instead, so the pane hides and parks its hosts (moveBefore).
  hostEvents.length = 0;
  narrowMode = true;
  vm.runInContext("applyWorkspaceLayout();", sandbox);
  assert.equal(pane.hidden, true);
  assert.equal(pane.dataset.wsTopologyKey, "HIDDEN");
  assert.equal(tileRoot.childNodes.length, 0);
  assert.equal(hostEvents.length, 1);
  assert.equal(hostEvents[0].op, "moveBefore", "parking on a narrow window must use moveBefore before old child removal");
  assert.equal(hostEvents[0].oldParentInTileRoot, true);
  assert.equal(hostEvents[0].oldParentConnected, true);
  assert.equal(hostEvents[0].newParentId, "ws-tool-park");
  assert.equal(hostEvents[0].newParentConnected, true);
  assert.equal(previewHost.parentElement, toolPark);
  assert.equal(previewHost.hidden, true);

  hostEvents.length = 0;
  narrowMode = false;
  vm.runInContext("applyWorkspaceLayout();", sandbox);
  assert.equal(pane.hidden, false);
  assert.equal(hostEvents.length, 1);
  assert.equal(hostEvents[0].op, "moveBefore", "returning to desktop split must moveBefore from #ws-tool-park into live leaf");
  assert.equal(hostEvents[0].oldParentId, "ws-tool-park");
  assert.equal(hostEvents[0].oldParentConnected, true);
  assert.equal(hostEvents[0].newParentInTileRoot, true);
  assert.equal(hostEvents[0].newParentConnected, true);
  assert.equal(tileRoot.contains(previewHost), true);
  assert.equal(previewHost.hidden, false);

  // 3d. Closing the last open tile on desktop (showPane === false):
  vm.runInContext('closeWsTool("files")', sandbox);
  assert.equal(vm.runInContext("collectWsTileLeaves(state.wsTileRoot).length", sandbox), 1);
  hostEvents.length = 0;
  vm.runInContext('closeWsTool("preview")', sandbox);
  assert.equal(pane.hidden, true);
  assert.equal(pane.dataset.wsTopologyKey, "HIDDEN");
  assert.equal(tileRoot.childNodes.length, 0);
  assert.equal(hostEvents.length, 1);
  assert.equal(hostEvents[0].op, "moveBefore", "closing last tile must park preview host via moveBefore before removing old wrapper");
  assert.equal(hostEvents[0].oldParentInTileRoot, true);
  assert.equal(hostEvents[0].oldParentConnected, true);
  assert.equal(hostEvents[0].newParentId, "ws-tool-park");
  assert.equal(hostEvents[0].newParentConnected, true);
  assert.equal(previewHost.parentElement, toolPark);
  assert.equal(previewHost.hidden, true);

  // Re-open Split(files, preview) for step 4 fallback assertions:
  vm.runInContext('openWsTool("files"); openWsTool("preview");', sandbox);
  assert.equal(tileRoot.contains(previewHost), true);

  // 4. Fallback when moveBefore is absent (e.g., Firefox / Safari / older Chromium):
  moveBeforeMode = "absent";
  hostEvents.length = 0;
  vm.runInContext('closeWsTool("files")', sandbox);
  assert.equal(hostEvents.length, 1);
  assert.equal(hostEvents[0].op, "appendChild", "must fall back cleanly to appendChild when moveBefore is absent");
  assert.equal(hostEvents[0].targetConnected, true);
  assert.equal(hostEvents[0].oldParentConnected, true);
  assert.equal(
    hostEvents.some((e) => e.targetId === "ws-tool-park"),
    false,
    "#ws-pod-preview-host must NEVER be parked in #ws-tool-park on fallback path either"
  );
  assert.equal(tileRoot.childNodes.length, 1);
  assert.equal(tileRoot.contains(previewHost), true);

  // 5. Fallback when moveBefore throws:
  moveBeforeMode = "throw";
  hostEvents.length = 0;
  vm.runInContext('openWsTool("terminal")', sandbox);
  assert.equal(hostEvents.length, 1);
  assert.equal(hostEvents[0].op, "appendChild", "must catch moveBefore exception and fall back to appendChild");
  assert.equal(tileRoot.contains(previewHost), true);

  // 6. Verify lastAuthRetry single-retry guard & explicit reload reset in Section 9c:
  const fakeWin = {};
  const fakeFrame = {
    _src: "",
    contentWindow: fakeWin,
    get src() { return this._src; },
    set src(v) { this._src = v; },
    getAttribute(k) { return k === "src" ? (this._src || null) : null; },
  };
  const fakeOverlay = { innerHTML: "", hidden: true };
  const fakeBody = { dataset: {} };
  const fakeForm = { elements: { port: { value: "3000", focus() {} }, path: { value: "/" } } };
  previewHost.dataset.podId = "pod-1";
  previewHost.querySelector = (sel) => {
    if (sel === "iframe.pod-preview-frame") return fakeFrame;
    if (sel === ".pod-preview-overlay") return fakeOverlay;
    if (sel === ".pod-preview-body") return fakeBody;
    if (sel === "form.pod-preview-bar") return fakeForm;
    return null;
  };

  vm.runInContext('sidebarPodPreview().podId = "pod-1"; sidebarPodPreview().mode = "iframe";', sandbox);
  await vm.runInContext('loadPodPreview(sidebarPodPreview(), "pod-1", 3000, "/")', sandbox);
  assert.equal(vm.runInContext("sidebarPodPreview().status", sandbox), "live");
  assert.equal(vm.runInContext("sidebarPodPreview().lastAuthRetry", sandbox), 0);

  // First auth_required triggers automatic recovery and preserves lastAuthRetry > 0 across the retry load:
  sandbox.authEvent = {
    source: fakeWin,
    origin: "https://3000-key.preview.test",
    data: { source: "ratchet-preview", code: "auth_required", status: 403 },
  };
  vm.runInContext("onPodPreviewMessage(authEvent)", sandbox);
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(vm.runInContext("sidebarPodPreview().status", sandbox), "live");
  assert.ok(vm.runInContext("sidebarPodPreview().lastAuthRetry", sandbox) > 0, "isAuthRetry load must keep cooldown timestamp to prevent loops");

  // Second auth_required inside cooldown stops at "expired" (no infinite loop):
  vm.runInContext("onPodPreviewMessage(authEvent)", sandbox);
  assert.equal(vm.runInContext("sidebarPodPreview().status", sandbox), "expired");

  // Explicit reload resets lastAuthRetry to 0 on reaching live:
  await vm.runInContext('loadPodPreview(sidebarPodPreview(), "pod-1", 3000, "/")', sandbox);
  assert.equal(vm.runInContext("sidebarPodPreview().status", sandbox), "live");
  assert.equal(vm.runInContext("sidebarPodPreview().lastAuthRetry", sandbox), 0, "explicit loadPodPreview must reset lastAuthRetry on live");
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`

	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(
		os.Environ(),
		"SECTION_1C="+section1c,
		"WS_DOM_SECTION="+wsDomSection,
		"SECTION_9C="+section9c,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Workspace moveBefore VM test failed: %v\n%s", err, string(out))
	}
}

func TestWorkspaceFileBrowserMultiSelectContextMenuAndDragMove(t *testing.T) {
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for workspace file browser multi-select VM test")
	}

	h := Handler()
	req := httptest.NewRequest(http.MethodGet, "/app.js", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js: status = %d", rec.Code)
	}
	appJS := rec.Body.String()

	// Regression checks for handleWorkspaceTreeKeydown wiring: must ONLY be invoked
	// in the main global keydown handler, NEVER inside contextMenuKeydown or the
	// voice.state === "recording" handler (where Escape must close the sidebar menu
	// or cancel voice recording without being swallowed by workspace tree selection).
	if totalRefs := strings.Count(appJS, "handleWorkspaceTreeKeydown("); totalRefs != 2 {
		t.Fatalf("expected exactly 2 occurrences of handleWorkspaceTreeKeydown( (1 definition + 1 call), got %d", totalRefs)
	}
	ctxMenuFn := appJS[strings.Index(appJS, "function contextMenuKeydown(e)"):strings.Index(appJS, "function contextMenuScroll(")]
	if strings.Contains(ctxMenuFn, "handleWorkspaceTreeKeydown") {
		t.Fatal("contextMenuKeydown must not call handleWorkspaceTreeKeydown")
	}
	voiceCommentIdx := strings.Index(appJS, "// Voice recording: Alt+M / Ctrl+Shift+M toggle")
	if voiceCommentIdx < 0 {
		t.Fatal("could not locate global voice keydown handler in app.js")
	}
	voiceRecRel := strings.Index(appJS[voiceCommentIdx:], `if (voice.state === "recording")`)
	if voiceRecRel < 0 {
		t.Fatal("could not locate voice.state === \"recording\" keydown block in app.js")
	}
	voiceRecStart := voiceCommentIdx + voiceRecRel
	voiceRecEnd := strings.Index(appJS[voiceRecStart:], `const isSpace =`)
	if voiceRecEnd <= 0 {
		t.Fatal("could not locate end of voice.state === \"recording\" keydown block in app.js")
	}
	voiceRecBlock := appJS[voiceRecStart : voiceRecStart+voiceRecEnd]
	if strings.Contains(voiceRecBlock, "handleWorkspaceTreeKeydown") {
		t.Fatal("voice.state === \"recording\" block must not call handleWorkspaceTreeKeydown")
	}
	if !strings.Contains(voiceRecBlock, `finishVoice(false)`) {
		t.Fatal("voice.state === \"recording\" block must still cancel recording on Escape via finishVoice(false)")
	}
	globalKeydownTail := appJS[voiceRecStart+voiceRecEnd:]
	if !strings.Contains(globalKeydownTail, "if (handleWorkspaceTreeKeydown(e)) return;") {
		t.Fatal("main global keydown handler must call handleWorkspaceTreeKeydown(e) after voice recording check")
	}

	sliceSection := func(startMarker, endMarker string) string {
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

	escSection := sliceSection("const ESC_MAP =", "function num(")
	roleSection := sliceSection("function isPodOwner(pod)", "function parsePodAptPackagesInput(text)")
	resetSection := sliceSection("function resetUnlockedWorkspaceState(podId)", "function applyUnlockedPodState(podId, res)")
	wsConstsSection := sliceSection("const WS_DRAG_MIME =", "const POD_DRAG_MIME =")
	wsStateSection := sliceSection("function getWsState(podId)", "function resolveWorkspaceRelative(filePath, rel)")
	treeRenderSection := sliceSection("function renderWorkspaceTreeRows(ws, pod)", "function renderLineNumberedCode(content, ws)")
	closeFileSection := sliceSection("function closeWorkspaceFile(ws)", "function pathDepth(p)")
	treeFetchSection := sliceSection("async function fetchWorkspaceDir(podId, dirPath)", "function applyViewerRetargetInPlace(view)")
	loadFileSection := sliceSection("async function loadWorkspaceFile(view, filePath, opts = {})", "// ---- Debounced event-driven workspace auto-refresh")
	dragPredsSection := sliceSection("function hasWsPathDrag(e)", "function resolveWorkspaceUploadTargetDir(e, ws)")
	opsSection := sliceSection("// ---- Workspace multi-select, context menu, modals & drag-move", "function wireWorkspaceDragDrop()")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

function makeEl(tag, opts = {}) {
  const classes = new Set(String(opts.className || "").split(/\s+/).filter(Boolean));
  const attrs = new Map();
  if (opts.attrs) {
    for (const [k, v] of Object.entries(opts.attrs)) attrs.set(k, String(v));
  }
  const el = {
    tagName: String(tag || "div").toUpperCase(),
    id: opts.id || "",
    dataset: Object.assign({}, opts.dataset || {}),
    style: {},
    innerHTML: "",
    textContent: "",
    hidden: Boolean(opts.hidden),
    disabled: false,
    value: opts.value || "",
    isContentEditable: Boolean(opts.isContentEditable),
    parentNode: opts.parent || null,
    children: [],
    selectionRange: null,
    focused: false,
    get isConnected() {
      let cur = this;
      while (cur) {
        if (cur === bodyEl) return true;
        cur = cur.parentNode;
      }
      return false;
    },
    classList: {
      add(...cs) { cs.forEach((c) => c && classes.add(c)); },
      remove(...cs) { cs.forEach((c) => classes.delete(c)); },
      contains(c) { return classes.has(c); },
      toggle(c, force) {
        const on = force === undefined ? !classes.has(c) : Boolean(force);
        if (on) classes.add(c); else classes.delete(c);
        return on;
      },
    },
    get className() { return [...classes].join(" "); },
    set className(v) {
      classes.clear();
      String(v || "").split(/\s+/).filter(Boolean).forEach((c) => classes.add(c));
    },
    setAttribute(k, v) { attrs.set(k, String(v)); },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    appendChild(child) {
      child.parentNode = this;
      this.children.push(child);
      return child;
    },
    removeChild(child) {
      const idx = this.children.indexOf(child);
      if (idx >= 0) this.children.splice(idx, 1);
      child.parentNode = null;
      return child;
    },
    remove() {
      if (this.parentNode) this.parentNode.removeChild(this);
    },
    contains(target) {
      let cur = target;
      while (cur) {
        if (cur === this) return true;
        cur = cur.parentNode;
      }
      return false;
    },
    matchesSelector(sel) {
      for (const rawPart of String(sel || "").split(",")) {
        const s = rawPart.trim();
        if (!s) continue;
        if (s === "input" && this.tagName === "INPUT") return true;
        if (s === "textarea" && this.tagName === "TEXTAREA") return true;
        if (s === "select" && this.tagName === "SELECT") return true;
        if (s === '[contenteditable]:not([contenteditable="false"])' && (this.isContentEditable || (attrs.has("contenteditable") && attrs.get("contenteditable") !== "false"))) return true;
        if ((s === '[contenteditable="true"]' || s === '[contenteditable=""]') && this.isContentEditable) return true;
        if (s.startsWith("#") && this.id === s.slice(1)) return true;
        if (s === ".ws-tree-row[data-path]" && classes.has("ws-tree-row") && this.dataset.path) return true;
        if (s === '.ws-tree-row[data-kind="file"]' && classes.has("ws-tree-row") && this.dataset.kind === "file") return true;
        if (s === '.ws-tree-row[data-kind="dir"][data-path]' && classes.has("ws-tree-row") && this.dataset.kind === "dir" && this.dataset.path) return true;
        if (s === ".ws-tree-dir[data-path]" && classes.has("ws-tree-dir") && this.dataset.path) return true;
        if (s.startsWith(".") && !s.includes("[") && !s.includes(" ") && classes.has(s.slice(1))) return true;
      }
      return false;
    },
    closest(sel) {
      let cur = this;
      while (cur) {
        if (typeof cur.matchesSelector === "function" && cur.matchesSelector(sel)) return cur;
        cur = cur.parentNode;
      }
      return null;
    },
    querySelector(sel) {
      if (sel === ".ws-tree-title-text") {
        return this.children.find((c) => c.classList && c.classList.contains("ws-tree-title-text")) || null;
      }
      if (sel === ".ws-tree-scroll") {
        let found = null;
        const walk = (n) => {
          if (found) return;
          if (n !== this && n.classList && n.classList.contains("ws-tree-scroll")) { found = n; return; }
          for (const ch of n.children || []) walk(ch);
        };
        walk(this);
        return found;
      }
      if (sel === '[name="new_name"]') return renameInputEl;
      return null;
    },
    querySelectorAll(sel) {
      if (sel === ".ws-drop-target" || sel === ".ws-tree-row") {
        const cls = sel.slice(1);
        const out = [];
        const walk = (n) => {
          if (n.classList && n.classList.contains(cls)) out.push(n);
          for (const ch of n.children || []) walk(ch);
        };
        walk(this);
        return out;
      }
      return [];
    },
    focus() {
      this.focused = true;
      docObj.activeElement = this;
    },
    setSelectionRange(s, e) {
      this.selectionRange = [s, e];
    },
    getBoundingClientRect() {
      return { width: 190, height: 80, left: 0, top: 0, right: 190, bottom: 80 };
    },
  };
  return el;
}

function makeDataTransfer() {
  const map = new Map();
  const extraTypes = new Set();
  return {
    effectAllowed: "all",
    dropEffect: "none",
    files: [],
    items: [],
    get types() { return [...new Set([...map.keys(), ...extraTypes])]; },
    addType(t) { extraTypes.add(t); },
    setData(k, v) { map.set(k, String(v)); },
    getData(k) { return map.get(k) || ""; },
  };
}

const bodyEl = makeEl("body");
const filesHostEl = makeEl("div", { id: "ws-files-host" });
const treeRailEl = makeEl("div", { className: "ws-tree-rail ws-tree-col" });
const treeHeaderEl = makeEl("div", { className: "ws-tree-header" });
const treeTitleTextEl = makeEl("span", { className: "ws-tree-title-text", dataset: { path: "/workspace" } });
treeHeaderEl.appendChild(treeTitleTextEl);
const treeScrollEl = makeEl("div", { className: "ws-tree-scroll" });
treeRailEl.appendChild(treeHeaderEl);
treeRailEl.appendChild(treeScrollEl);
filesHostEl.appendChild(treeRailEl);
bodyEl.appendChild(filesHostEl);

const rowDocsDir = makeEl("button", {
  className: "ws-tree-row ws-tree-dir",
  dataset: { path: "/workspace/docs", kind: "dir" },
});
const rowDocsGuide = makeEl("button", {
  className: "ws-tree-row ws-tree-file",
  dataset: { path: "/workspace/docs/guide.md", kind: "file" },
});
const rowSrcDir = makeEl("button", {
  className: "ws-tree-row ws-tree-dir",
  dataset: { path: "/workspace/src", kind: "dir" },
});
const rowSrcSubDir = makeEl("button", {
  className: "ws-tree-row ws-tree-dir",
  dataset: { path: "/workspace/src/sub", kind: "dir" },
});
const rowReadme = makeEl("button", {
  className: "ws-tree-row ws-tree-file",
  dataset: { path: "/workspace/notes.md", kind: "file" },
});
[rowDocsDir, rowDocsGuide, rowSrcDir, rowSrcSubDir, rowReadme].forEach((r) => treeScrollEl.appendChild(r));

const plainInputEl = makeEl("input");
const terminalHostEl = makeEl("div", { id: "ws-terminal-host", className: "xterm" });
const termInnerEl = makeEl("div");
terminalHostEl.appendChild(termInnerEl);
const previewHostEl = makeEl("div", { id: "ws-pod-preview-host", className: "pod-preview-host" });
bodyEl.appendChild(plainInputEl);
bodyEl.appendChild(terminalHostEl);
bodyEl.appendChild(previewHostEl);

let modalState = null; // { title, bodyHTML, footerHTML }
let modalErrorEl = makeEl("div", { id: "ws-op-modal-error", hidden: true });
let deleteConfirmBtnEl = makeEl("button", { id: "ws-delete-confirm-btn" });
let renameSubmitBtnEl = makeEl("button", { id: "ws-rename-submit-btn" });
let moveConfirmBtnEl = makeEl("button", { id: "ws-move-confirm-btn" });
let renameInputEl = makeEl("input", { id: "ws-rename-input" });

const docListeners = new Map();
const winListeners = new Map();
const docObj = {
  body: bodyEl,
  activeElement: bodyEl,
  createElement: (tag) => makeEl(tag),
  querySelectorAll: () => [],
  addEventListener(type, fn) {
    if (!docListeners.has(type)) docListeners.set(type, []);
    docListeners.get(type).push(fn);
  },
  removeEventListener(type, fn) {
    const arr = docListeners.get(type) || [];
    const idx = arr.indexOf(fn);
    if (idx >= 0) arr.splice(idx, 1);
  },
};

const winObj = {
  innerWidth: 800,
  innerHeight: 600,
  location: { search: "" },
  addEventListener(type, fn) {
    if (!winListeners.has(type)) winListeners.set(type, []);
    winListeners.get(type).push(fn);
  },
  removeEventListener(type, fn) {
    const arr = winListeners.get(type) || [];
    const idx = arr.indexOf(fn);
    if (idx >= 0) arr.splice(idx, 1);
  },
};

const storeMap = new Map();
const toasts = [];
const apiCalls = [];
const openedTargets = [];
const openedDirs = [];

const pod1 = {
  id: "pod-1",
  slug: "alpha",
  display_name: "Alpha",
  member_role: "editor",
  encrypted: false,
  locked: false,
  bots: [{ id: "bot-1", pod_id: "pod-1", name: "coder" }],
};

// Virtual backend filesystem for pod-1:
const vfsDirs = new Set(["/workspace", "/workspace/docs", "/workspace/src", "/workspace/src/sub", "/workspace/archive"]);
const vfsFiles = new Map([
  ["/workspace/docs/guide.md", "# Guide\nHello"],
  ["/workspace/docs/api.md", "# API"],
  ["/workspace/src/app.js", "console.log(1);"],
  ["/workspace/src/sub/helper.js", "export const x = 1;"],
  ["/workspace/notes.md", "Initial notes"],
  ["/workspace/todo.txt", "Ship feature"],
  ["/workspace/archive/notes.md", "Existing archived notes"],
]);

function listVfsDir(dir) {
  if (!vfsDirs.has(dir)) {
    const err = new Error("directory not found");
    err.status = 404;
    throw err;
  }
  const entries = [];
  for (const d of [...vfsDirs].sort()) {
    if (d === dir) continue;
    const par = d.slice(0, d.lastIndexOf("/")) || "/workspace";
    if (par === dir) {
      const hasChild =
        [...vfsDirs].some((sd) => sd.startsWith(d + "/")) ||
        [...vfsFiles.keys()].some((fp) => fp.startsWith(d + "/"));
      entries.push({ name: d.split("/").pop(), path: d, is_dir: true, empty: !hasChild, size: 0 });
    }
  }
  for (const [fp, content] of [...vfsFiles.entries()].sort((a, b) => a[0].localeCompare(b[0]))) {
    const par = fp.slice(0, fp.lastIndexOf("/")) || "/workspace";
    if (par === dir) {
      entries.push({ name: fp.split("/").pop(), path: fp, is_dir: false, size: content.length });
    }
  }
  return { path: dir, entries };
}

let nextApiOverride = null;
let filesVisible = true;
let onRenderWorkspaceTreeIfVisible = null;

const sandbox = {
  TextEncoder,
  URLSearchParams,
  window: winObj,
  document: docObj,
  ICON_WS_TREE_COLLAPSE: "<svg></svg>",
  ICON_WS_UPLOAD: "<svg></svg>",
  ICON_WS_COLLAPSE_ALL: "<svg></svg>",
  state: {
    me: { user: "u-editor", username: "editor", role: "user" },
    pods: [pod1],
    workspaceByPod: new Map(),
    filesViews: new Map(),
    filesTreeMode: "auto",
  },
  storageGet: (k) => (storeMap.has(k) ? storeMap.get(k) : null),
  storageSet: (k, v) => storeMap.set(k, String(v)),
  selectedPod: () => pod1,
  isPodLocked: (p) => Boolean(p && p.locked),
  isModalOpen: () => Boolean(modalState),
  isWorkspaceFilesVisible: () => filesVisible,
  isWorkspaceFilesVisibleForPod: (pid) => filesVisible && pid === pod1.id,
  workspaceFilesHost: () => filesHostEl,
  hasWsToolDrag: () => false,
  clearChatWorkspaceDropHighlight: () => {},
  renderFilesTreeModeControl: () => '<div class="ws-tree-mode-seg"></div>',
  fileIcon: () => "📄",
  fmtBytes: (n) => n + " B",
  normalizeAnchorInput: (s) => String(s || "").trim(),
  applyViewerRetargetInPlace: () => false,
  workspacePreviewUnchanged: () => false,
  renderWorkspaceTreeIfVisible: (pid) => {
    if (typeof onRenderWorkspaceTreeIfVisible === "function") onRenderWorkspaceTreeIfVisible(pid);
  },
  renderWorkspacePaneIfVisible: () => {},
  renderWorkspaceAfterMutation: () => {},
  field: (label, inputHTML) => '<div class="field"><label>' + label + "</label>" + inputHTML + "</div>",
  toast: (msg, kind) => toasts.push({ msg, kind }),
  $: (sel) => {
    if (sel === "#ws-op-modal-error") return modalErrorEl;
    if (sel === "#ws-delete-confirm-btn") return deleteConfirmBtnEl;
    if (sel === "#ws-rename-submit-btn") return renameSubmitBtnEl;
    if (sel === "#ws-move-confirm-btn") return moveConfirmBtnEl;
    if (sel === "#ws-rename-input") return renameInputEl;
    return null;
  },
  openModal: (title, bodyHTML, opts = {}) => {
    if (typeof sandbox.closeWorkspaceContextMenu === "function") {
      sandbox.closeWorkspaceContextMenu();
    }
    modalErrorEl = makeEl("div", { id: "ws-op-modal-error", hidden: true });
    deleteConfirmBtnEl = makeEl("button", { id: "ws-delete-confirm-btn" });
    renameSubmitBtnEl = makeEl("button", { id: "ws-rename-submit-btn" });
    moveConfirmBtnEl = makeEl("button", { id: "ws-move-confirm-btn" });
    const valMatch = String(bodyHTML || "").match(/id="ws-rename-input"[^>]*value="([^"]*)"/);
    renameInputEl = makeEl("input", { id: "ws-rename-input", value: valMatch ? valMatch[1] : "" });
    modalState = {
      title,
      bodyHTML: String(bodyHTML || ""),
      footerHTML: String(opts.footerHTML || ""),
    };
    if (typeof opts.onMount === "function") opts.onMount();
  },
  closeModal: () => {
    if (typeof sandbox.clearPendingWorkspaceModalOp === "function") {
      sandbox.clearPendingWorkspaceModalOp();
    }
    modalState = null;
  },
  openWorkspaceDirectory: (podId, dirPath) => {
    const ws = sandbox.getWsState(podId);
    ws.filePath = "";
    ws.dirPath = dirPath;
    openedDirs.push({ podId, dirPath });
  },
  openWorkspaceTarget: (podId, path, opts = {}) => {
    openedTargets.push({ podId, path, opts });
    return sandbox.loadWorkspaceFile(podId, path, opts);
  },
  api: async (url, init = {}) => {
    const method = (init && init.method) || "GET";
    // api() takes the body as an object and encodes it itself.
    const body = init && init.body !== undefined ? init.body : null;
    assert.ok(body === null || typeof body === "object", "api() is given an object body, not a JSON string: " + url);
    apiCalls.push({ method, url, body });
    if (nextApiOverride) {
      const fn = nextApiOverride;
      nextApiOverride = null;
      return fn(method, url, body);
    }
    const u = new URL(url, "http://ratchet.local");
    if (method === "GET" && u.pathname === "/api/pods/pod-1/workspace/list") {
      return listVfsDir(u.searchParams.get("path") || "/workspace");
    }
    if (method === "GET" && u.pathname === "/api/pods/pod-1/workspace/view") {
      const fp = u.searchParams.get("path") || "";
      if (!vfsFiles.has(fp)) {
        const err = new Error("file not found");
        err.status = 404;
        throw err;
      }
      const c = vfsFiles.get(fp);
      return { path: fp, name: fp.split("/").pop(), kind: "markdown", mime: "text/markdown", content: c, total_size: c.length };
    }
    if (method === "POST" && u.pathname === "/api/pods/pod-1/workspace/delete") {
      const deleted = [];
      for (const p of body.paths) {
        if (vfsDirs.has(p)) {
          vfsDirs.delete(p);
          for (const d of [...vfsDirs]) if (d.startsWith(p + "/")) vfsDirs.delete(d);
          for (const k of [...vfsFiles.keys()]) if (k.startsWith(p + "/")) vfsFiles.delete(k);
          deleted.push(p);
        } else if (vfsFiles.has(p)) {
          vfsFiles.delete(p);
          deleted.push(p);
        }
      }
      return { deleted };
    }
    if (method === "POST" && u.pathname === "/api/pods/pod-1/workspace/rename") {
      const src = body.path;
      const par = src.slice(0, src.lastIndexOf("/")) || "/workspace";
      const dst = par + "/" + body.new_name;
      if (vfsFiles.has(dst) || vfsDirs.has(dst)) {
        const err = new Error("workspace destination already exists: " + dst);
        err.status = 409;
        throw err;
      }
      if (vfsFiles.has(src)) {
        vfsFiles.set(dst, vfsFiles.get(src));
        vfsFiles.delete(src);
      } else if (vfsDirs.has(src)) {
        vfsDirs.delete(src);
        vfsDirs.add(dst);
        for (const d of [...vfsDirs]) {
          if (d.startsWith(src + "/")) {
            vfsDirs.delete(d);
            vfsDirs.add(dst + d.slice(src.length));
          }
        }
        for (const [k, v] of [...vfsFiles.entries()]) {
          if (k.startsWith(src + "/")) {
            vfsFiles.delete(k);
            vfsFiles.set(dst + k.slice(src.length), v);
          }
        }
      }
      return { from: src, to: dst, path: dst, name: body.new_name };
    }
    if (method === "POST" && u.pathname === "/api/pods/pod-1/workspace/move") {
      const destDir = body.dest_dir;
      const moved = [];
      for (const src of body.paths) {
        const dst = destDir + "/" + src.split("/").pop();
        if (vfsFiles.has(dst) || vfsDirs.has(dst)) {
          const err = new Error("workspace destination already exists: " + dst);
          err.status = 409;
          throw err;
        }
      }
      for (const src of body.paths) {
        const dst = destDir + "/" + src.split("/").pop();
        if (vfsFiles.has(src)) {
          vfsFiles.set(dst, vfsFiles.get(src));
          vfsFiles.delete(src);
        } else if (vfsDirs.has(src)) {
          vfsDirs.delete(src);
          vfsDirs.add(dst);
          for (const d of [...vfsDirs]) {
            if (d.startsWith(src + "/")) {
              vfsDirs.delete(d);
              vfsDirs.add(dst + d.slice(src.length));
            }
          }
          for (const [k, v] of [...vfsFiles.entries()]) {
            if (k.startsWith(src + "/")) {
              vfsFiles.delete(k);
              vfsFiles.set(dst + k.slice(src.length), v);
            }
          }
        }
        moved.push({ from: src, to: dst });
      }
      return { dest_dir: destDir, moved };
    }
    throw new Error("unexpected api call: " + method + " " + url);
  },
};

vm.createContext(sandbox);
for (const envKey of [
  "ESC_SECTION",
  "ROLE_SECTION",
  "RESET_SECTION",
  "WS_CONSTS_SECTION",
  "WS_STATE_SECTION",
  "TREE_RENDER_SECTION",
  "CLOSE_FILE_SECTION",
  "TREE_FETCH_SECTION",
  "LOAD_FILE_SECTION",
  "DRAG_PREDS_SECTION",
  "OPS_SECTION",
]) {
  vm.runInContext(process.env[envKey], sandbox);
}

(async () => {
  const ws = sandbox.getWsState(pod1.id);
  ws.openDirs.add("/workspace/docs");
  await sandbox.hydrateWorkspaceTree(pod1.id, { force: true });

  // Visible order with /workspace/docs expanded:
  // 0: /workspace/archive
  // 1: /workspace/docs
  // 2: /workspace/docs/api.md
  // 3: /workspace/docs/guide.md
  // 4: /workspace/src
  // 5: /workspace/notes.md
  // 6: /workspace/todo.txt
  const vis = [...sandbox.getVisibleWorkspaceTreePaths(ws)];
  assert.deepEqual(vis, [
    "/workspace/archive",
    "/workspace/docs",
    "/workspace/docs/api.md",
    "/workspace/docs/guide.md",
    "/workspace/src",
    "/workspace/notes.md",
    "/workspace/todo.txt",
  ]);

  // -------------------------------------------------------------------------
  // 1. Plain click, Ctrl+Click, Shift+Click range select, Escape clear & DOM rendering
  // -------------------------------------------------------------------------
  sandbox.handleWorkspaceTreeRowClick(pod1, "/workspace/docs/api.md", "file", {});
  await new Promise((r) => setTimeout(r, 0));
  assert.deepEqual([...ws.selectedPaths], ["/workspace/docs/api.md"]);
  assert.equal(ws.selectionAnchorPath, "/workspace/docs/api.md");
  assert.equal(ws.filePath, "/workspace/docs/api.md", "plain click opens file in viewer");

  // Ctrl+Click toggles without navigating away from open viewer:
  sandbox.handleWorkspaceTreeRowClick(pod1, "/workspace/notes.md", "file", { ctrlKey: true, preventDefault() {} });
  assert.deepEqual([...ws.selectedPaths], ["/workspace/docs/api.md", "/workspace/notes.md"]);
  assert.equal(ws.selectionAnchorPath, "/workspace/notes.md");
  assert.equal(ws.filePath, "/workspace/docs/api.md", "Ctrl+Click must NOT change open ws.filePath");

  // Cmd+Click (metaKey) toggles item off:
  sandbox.handleWorkspaceTreeRowClick(pod1, "/workspace/docs/api.md", "file", { metaKey: true, preventDefault() {} });
  assert.deepEqual([...ws.selectedPaths], ["/workspace/notes.md"]);

  // Shift+Click selects contiguous visible range between anchor (/workspace/docs/api.md) and /workspace/notes.md:
  sandbox.handleWorkspaceTreeRowClick(pod1, "/workspace/docs/api.md", "file", {});
  await new Promise((r) => setTimeout(r, 0));
  sandbox.handleWorkspaceTreeRowClick(pod1, "/workspace/notes.md", "file", { shiftKey: true, preventDefault() {} });
  assert.deepEqual([...ws.selectedPaths], [
    "/workspace/docs/api.md",
    "/workspace/docs/guide.md",
    "/workspace/src",
    "/workspace/notes.md",
  ]);

  // Render tree rows & header: verify .is-selected, aria-selected="true", draggable="true", and selection bar:
  const rowsHTML = sandbox.renderWorkspaceTreeRows(ws, pod1);
  assert.match(rowsHTML, /data-path="\/workspace\/docs\/guide\.md"[^>]*aria-selected="true"[^>]*draggable="true"/);
  assert.match(rowsHTML, /class="ws-tree-row ws-tree-file\s+selected is-selected"/);
  const headerHTML = sandbox.renderWorkspaceTreeHeader(pod1, ws);
  assert.match(headerHTML, /4 selected/);
  assert.match(headerHTML, /data-action="ws-delete-selected"/);

  // Viewer role renders draggable="false" and hides mutating Delete button in selection bar:
  pod1.member_role = "viewer";
  const viewerRowsHTML = sandbox.renderWorkspaceTreeRows(ws, pod1);
  assert.match(viewerRowsHTML, /draggable="false"/);
  assert.equal(sandbox.renderWorkspaceTreeHeader(pod1, ws).includes('data-action="ws-delete-selected"'), false);
  pod1.member_role = "editor";

  // Escape inside tree clears multi-selection:
  rowReadme.focus();
  let escPrevented = false;
  const escHandled = sandbox.handleWorkspaceTreeKeydown({
    key: "Escape",
    target: rowReadme,
    preventDefault() { escPrevented = true; },
    stopPropagation() {},
  });
  assert.equal(escHandled, true);
  assert.equal(escPrevented, true);
  assert.equal(ws.selectedPaths.size, 0);

  // -------------------------------------------------------------------------
  // 2. Delete key shortcut guards & confirmation modal + post-delete reconciliation
  // -------------------------------------------------------------------------
  sandbox.handleWorkspaceTreeRowClick(pod1, "/workspace/todo.txt", "file", {});
  await new Promise((r) => setTimeout(r, 0));
  assert.equal(ws.filePath, "/workspace/todo.txt");

  // Delete key inside <input> or terminal or preview host MUST NOT trigger modal:
  plainInputEl.focus();
  assert.equal(sandbox.handleWorkspaceTreeKeydown({ key: "Delete", target: plainInputEl }), false);
  assert.equal(modalState, null);

  termInnerEl.focus();
  assert.equal(sandbox.handleWorkspaceTreeKeydown({ key: "Delete", target: termInnerEl }), false);
  assert.equal(modalState, null);

  previewHostEl.focus();
  assert.equal(sandbox.handleWorkspaceTreeKeydown({ key: "Delete", target: previewHostEl }), false);
  assert.equal(modalState, null);

  // contenteditable="plaintext-only" MUST NOT trigger tree shortcuts:
  const plainEditableEl = makeEl("div", { attrs: { contenteditable: "plaintext-only" } });
  treeScrollEl.appendChild(plainEditableEl);
  plainEditableEl.focus();
  assert.equal(sandbox.handleWorkspaceTreeKeydown({ key: "Delete", target: plainEditableEl }), false);
  assert.equal(modalState, null);
  plainEditableEl.remove();

  // Hidden files host (isWorkspaceFilesVisible() === false) MUST NOT handle tree shortcuts even with stale focus:
  rowReadme.focus();
  filesVisible = false;
  assert.equal(sandbox.handleWorkspaceTreeKeydown({ key: "Delete", target: rowReadme }), false);
  assert.equal(sandbox.handleWorkspaceTreeKeydown({ key: "Escape", target: rowReadme }), false);
  assert.equal(modalState, null);
  filesVisible = true;

  // Delete key for Viewer role MUST NOT trigger:
  pod1.member_role = "viewer";
  rowReadme.focus();
  assert.equal(sandbox.handleWorkspaceTreeKeydown({ key: "Delete", target: rowReadme }), false);
  assert.equal(modalState, null);
  pod1.member_role = "editor";

  // Delete key when focused inside tree opens Delete Item? modal with pinned footer:
  treeScrollEl.focus();
  assert.equal(
    sandbox.handleWorkspaceTreeKeydown({
      key: "Delete",
      target: treeScrollEl,
      preventDefault() {},
      stopPropagation() {},
    }),
    true
  );
  assert.ok(modalState, "Delete key inside tree must open confirmation modal");
  assert.equal(modalState.title, "Delete Item?");
  assert.match(modalState.bodyHTML, /\/workspace\/todo\.txt/);
  assert.match(modalState.footerHTML, /data-action="ws-confirm-delete"/);

  // Delete key while modal is already open MUST NOT re-trigger:
  assert.equal(sandbox.handleWorkspaceTreeKeydown({ key: "Delete", target: treeScrollEl }), false);

  // Confirm delete -> POST /workspace/delete, closes open ws.filePath (/workspace/todo.txt), clears selection:
  await sandbox.confirmWorkspaceDelete();
  assert.equal(modalState, null);
  assert.equal(ws.filePath, "", "deleting currently open file must close viewer cleanly");
  assert.equal(ws.selectedPaths.size, 0);
  assert.equal(vfsFiles.has("/workspace/todo.txt"), false);
  assert.equal(
    apiCalls.some((c) => c.method === "POST" && c.url === "/api/pods/pod-1/workspace/delete" && c.body.paths[0] === "/workspace/todo.txt"),
    true
  );

  // -------------------------------------------------------------------------
  // 3. Right-click context menu rules (single vs multi-select vs unselected)
  // -------------------------------------------------------------------------
  // Select 2 items via Ctrl+Click:
  sandbox.handleWorkspaceTreeRowClick(pod1, "/workspace/docs/guide.md", "file", {});
  await new Promise((r) => setTimeout(r, 0));
  sandbox.handleWorkspaceTreeRowClick(pod1, "/workspace/notes.md", "file", { ctrlKey: true });
  assert.deepEqual([...ws.selectedPaths], ["/workspace/docs/guide.md", "/workspace/notes.md"]);

  // Right-click on ALREADY selected item (/workspace/notes.md) preserves multi-selection and offers Delete 2 items (NO Rename!):
  assert.equal(
    sandbox.handleWorkspaceTreeContextMenu({
      target: rowReadme,
      clientX: 790,
      clientY: 590,
      preventDefault() {},
      stopPropagation() {},
    }),
    true
  );
  let menuEl = bodyEl.children.find((c) => c.classList && c.classList.contains("ws-context-menu"));
  assert.ok(menuEl, "context menu mounted");
  assert.deepEqual([...ws.selectedPaths], ["/workspace/docs/guide.md", "/workspace/notes.md"]);
  assert.match(menuEl.innerHTML, /Delete 2 items…/);
  assert.equal(menuEl.innerHTML.includes("ws-ctx-rename"), false, "multi-select context menu must NOT offer Rename");
  // Viewport clamping (790, 590 clamped inside 800x600 viewport):
  assert.ok(parseInt(menuEl.style.left, 10) <= 800 - 190 - 8, "context menu X clamped within viewport");
  assert.ok(parseInt(menuEl.style.top, 10) <= 600 - 80 - 8, "context menu Y clamped within viewport");

  // Right-click on UNSELECTED item (/workspace/docs) replaces selection with [/workspace/docs],
  // re-queries and focuses the live row after renderWorkspaceTreeIfVisible detaches the old row,
  // and offers Rename + Delete:
  let replacedDocsRow = null;
  rowDocsDir.focused = false;
  onRenderWorkspaceTreeIfVisible = () => {
    rowDocsDir.remove();
    replacedDocsRow = makeEl("button", {
      className: "ws-tree-row ws-tree-dir",
      dataset: { path: "/workspace/docs", kind: "dir" },
    });
    treeScrollEl.appendChild(replacedDocsRow);
  };
  assert.equal(
    sandbox.handleWorkspaceTreeContextMenu({
      target: rowDocsDir,
      clientX: 120,
      clientY: 140,
      preventDefault() {},
      stopPropagation() {},
    }),
    true
  );
  onRenderWorkspaceTreeIfVisible = null;
  assert.equal(rowDocsDir.isConnected, false, "old row was detached during re-render");
  assert.equal(rowDocsDir.focused, false, "must NOT focus detached row");
  assert.ok(replacedDocsRow && replacedDocsRow.isConnected, "new live row is connected");
  assert.equal(replacedDocsRow.focused, true, "live re-rendered row must receive focus");
  assert.equal(docObj.activeElement, replacedDocsRow);
  menuEl = bodyEl.children.find((c) => c.classList && c.classList.contains("ws-context-menu"));
  assert.ok(menuEl);
  assert.deepEqual([...ws.selectedPaths], ["/workspace/docs"]);
  assert.equal(menuEl.innerHTML.includes('data-action="ws-ctx-rename"'), true);
  assert.equal(menuEl.innerHTML.includes('data-action="ws-ctx-delete"'), true);

  // Escape dismisses open context menu before clearing selection:
  assert.equal(sandbox.handleWorkspaceTreeKeydown({ key: "Escape", target: replacedDocsRow }), true);
  assert.equal(bodyEl.children.some((c) => c.classList && c.classList.contains("ws-context-menu")), false);
  assert.deepEqual([...ws.selectedPaths], ["/workspace/docs"], "first Escape dismisses menu only");

  // -------------------------------------------------------------------------
  // 4. Rename modal: stem selection, 409 inline error, and open-file ancestor remap
  // -------------------------------------------------------------------------
  // Open /workspace/docs/guide.md in viewer first:
  await sandbox.loadWorkspaceFile(pod1.id, "/workspace/docs/guide.md");
  assert.equal(ws.filePath, "/workspace/docs/guide.md");

  // Open Rename modal on file /workspace/notes.md -> verify stem selection [0, 5]:
  sandbox.openWorkspaceRenameModal(pod1, "/workspace/notes.md");
  assert.ok(modalState);
  assert.equal(modalState.title, "Rename");
  assert.equal(renameInputEl.focused, true);
  assert.deepEqual(renameInputEl.selectionRange, [0, 5], "filename stem 'notes' selected before '.md'");

  // Simulate 409 Conflict -> modal stays open and displays inline error:
  nextApiOverride = async () => {
    const err = new Error("destination already exists");
    err.status = 409;
    throw err;
  };
  renameInputEl.value = "taken.md";
  await sandbox.submitWorkspaceRename(null);
  assert.ok(modalState, "modal must stay open on 409 Conflict");
  assert.equal(modalErrorEl.hidden, false);
  assert.match(modalErrorEl.textContent, /already exists/);

  // Now rename ancestor directory /workspace/docs -> /workspace/handbook while /workspace/docs/guide.md is open!
  sandbox.openWorkspaceRenameModal(pod1, "/workspace/docs");
  renameInputEl.value = "handbook";
  await sandbox.submitWorkspaceRename(null);
  assert.equal(modalState, null, "modal closes on successful rename");
  assert.equal(ws.filePath, "/workspace/handbook/guide.md", "open file inside renamed folder must remap to new path");
  assert.equal(ws.openDirs.has("/workspace/handbook"), true, "openDirs must remap renamed folder");
  assert.equal(ws.openDirs.has("/workspace/docs"), false);
  assert.equal(ws.file && ws.file.path, "/workspace/handbook/guide.md", "open file reloaded at remapped path");

  // -------------------------------------------------------------------------
  // 5. Drag-and-drop move: guards, invalid target rejection, OS upload isolation, & multi-move
  // -------------------------------------------------------------------------
  // Multi-select /workspace/src, /workspace/src/sub (descendant!), and /workspace/notes.md:
  ws.selectedPaths = new Set(["/workspace/src", "/workspace/src/sub", "/workspace/notes.md"]);
  const dt = makeDataTransfer();
  const dragPayload = sandbox.startWorkspaceTreeRowDrag(pod1, "/workspace/src", { dataTransfer: dt });
  assert.deepEqual([...dragPayload.paths], ["/workspace/src", "/workspace/notes.md"], "descendant /workspace/src/sub must be deduped from drag payload");
  assert.equal(dt.types.includes("application/x-ratchet-ws-paths"), true);

  // Even if browser attaches "Files" type, internal tree drag MUST NOT trigger external OS upload guard:
  dt.addType("Files");
  assert.equal(sandbox.hasWsTreeMoveDrag({ dataTransfer: dt }), true);
  assert.equal(sandbox.hasExternalFileDrag({ dataTransfer: dt }), false, "internal tree drag must NEVER trigger OS file upload dropzone");

  // Invalid drop targets rejected on dragover:
  // a) Dropping onto a file row:
  assert.equal(sandbox.handleWorkspaceTreeMoveDragOver({ target: rowReadme, dataTransfer: dt }, filesHostEl), false);
  assert.equal(dt.dropEffect, "none");
  // b) Dropping directory /workspace/src onto itself:
  assert.equal(sandbox.handleWorkspaceTreeMoveDragOver({ target: rowSrcDir, dataTransfer: dt }, filesHostEl), false);
  // c) Dropping directory /workspace/src onto its own descendant /workspace/src/sub:
  assert.equal(sandbox.handleWorkspaceTreeMoveDragOver({ target: rowSrcSubDir, dataTransfer: dt }, filesHostEl), false);
  // d) Dropping onto exact same parent (/workspace) when all dragged items already live in /workspace:
  assert.equal(sandbox.handleWorkspaceTreeMoveDragOver({ target: treeScrollEl, dataTransfer: dt }, filesHostEl), false);

  // Valid drop onto /workspace/archive folder highlights target and opens Move 2 Items? modal:
  const rowArchiveDir = makeEl("button", {
    className: "ws-tree-row ws-tree-dir",
    dataset: { path: "/workspace/archive", kind: "dir" },
    parent: treeScrollEl,
  });
  treeScrollEl.appendChild(rowArchiveDir);

  assert.equal(
    sandbox.handleWorkspaceTreeMoveDragOver(
      { target: rowArchiveDir, dataTransfer: dt, preventDefault() {}, stopPropagation() {} },
      filesHostEl
    ),
    true
  );
  assert.equal(dt.dropEffect, "move");
  assert.equal(rowArchiveDir.classList.contains("ws-drop-target"), true);

  assert.equal(
    sandbox.handleWorkspaceTreeMoveDrop(
      { target: rowArchiveDir, dataTransfer: dt, preventDefault() {}, stopPropagation() {} },
      filesHostEl
    ),
    true
  );
  assert.equal(rowArchiveDir.classList.contains("ws-drop-target"), false);
  assert.ok(modalState);
  assert.equal(modalState.title, "Move 2 Items?");
  assert.match(modalState.bodyHTML, /\/workspace\/archive/);
  assert.match(modalState.footerHTML, /data-action="ws-confirm-move"/);

  // First confirm attempt hits 409 collision because /workspace/archive/notes.md already exists -> inline error, modal stays open!
  await sandbox.confirmWorkspaceMove();
  assert.ok(modalState, "Move modal must stay open on 409 collision");
  assert.equal(modalErrorEl.hidden, false);
  assert.match(modalErrorEl.textContent, /already exists/);

  // Remove colliding file in VFS and confirm again -> succeeds, moves both into /workspace/archive, expands /workspace/archive:
  vfsFiles.delete("/workspace/archive/notes.md");
  // Open /workspace/src/app.js in viewer before confirming so we verify ancestor move remaps ws.filePath!
  await sandbox.loadWorkspaceFile(pod1.id, "/workspace/src/app.js");
  assert.equal(ws.filePath, "/workspace/src/app.js");

  await sandbox.confirmWorkspaceMove();
  assert.equal(modalState, null);
  assert.equal(ws.selectedPaths.size, 0);
  assert.equal(ws.openDirs.has("/workspace/archive"), true, "destination folder auto-expanded after move");
  assert.equal(ws.filePath, "/workspace/archive/src/app.js", "open file inside moved folder remapped to new path");
  assert.equal(vfsFiles.has("/workspace/archive/notes.md"), true);
  assert.equal(vfsFiles.has("/workspace/archive/src/sub/helper.js"), true);

  // Resetting workspace state clears multi-select state:
  ws.selectedPaths.add("/workspace/archive/notes.md");
  ws.selectionAnchorPath = "/workspace/archive/notes.md";
  sandbox.resetUnlockedWorkspaceState(pod1.id);
  assert.equal(ws.selectedPaths.size, 0);
  assert.equal(ws.selectionAnchorPath, "");
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`

	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(
		os.Environ(),
		"ESC_SECTION="+escSection,
		"ROLE_SECTION="+roleSection,
		"RESET_SECTION="+resetSection,
		"WS_CONSTS_SECTION="+wsConstsSection,
		"WS_STATE_SECTION="+wsStateSection,
		"TREE_RENDER_SECTION="+treeRenderSection,
		"CLOSE_FILE_SECTION="+closeFileSection,
		"TREE_FETCH_SECTION="+treeFetchSection,
		"LOAD_FILE_SECTION="+loadFileSection,
		"DRAG_PREDS_SECTION="+dragPredsSection,
		"OPS_SECTION="+opsSection,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Workspace file browser multi-select VM test failed: %v\n%s", err, string(out))
	}
}

func TestPersistIntermediateAssistantCommentary(t *testing.T) {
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
	for _, want := range []string{
		".turn-interim-notes",
		".turn-interim-note",
		".activity-step-head.commentary",
		".activity-step-body.commentary",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("styles.css missing intermediate commentary rule %q", want)
		}
	}

	appJS := getAsset("/app.js")
	markedJS := getAsset("/vendor/marked.min.js")

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for intermediate commentary VM test")
	}

	sliceSection := func(startMarker, endMarker string) string {
		t.Helper()
		s := strings.Index(appJS, startMarker)
		if s < 0 {
			t.Fatalf("missing start marker %q", startMarker)
		}
		e := strings.Index(appJS[s:], endMarker)
		if e <= 0 {
			t.Fatalf("missing end marker %q after %q", endMarker, startMarker)
		}
		return appJS[s : s+e]
	}

	escSection := sliceSection("const ESC_MAP =", "function num(")
	mdSection := sliceSection("function prettyArgs(args)", "const ALERT_TYPES =")
	ttsReplySection := sliceSection("function isFinalAssistantReply(msg)", "function hydrateUnreadState()")
	timelineSection := sliceSection("function isStepMessage(m)", "// 5. Thread mount & non-destructive region updates")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

const pod = { id: "pod-1", slug: "main", locked: false, role: "owner" };
const bot = { id: "bot-1", name: "coder", display_name: "Coder", pod_id: "pod-1", kind: "bot" };
const botStates = new Map([["bot-1", { state: "sleeping", current_activity: "" }]]);
const streams = new Map();

const sandbox = {
  URL,
  location: { origin: "https://ratchet.test" },
  fmtShortWhen: () => "12:00",
  fmtDate: () => "2026-12-16",
  normalizePodPreviewPath: (p) => p || "/",
  isAnyPodPreviewEnabled: () => true,
  isTaskBot: (b) => Boolean(b && b.kind === "task"),
  findBot: (id) => (id === "bot-1" ? bot : null),
  findPodForBot: () => pod,
  isPodLocked: (p) => Boolean(p && p.locked),
  botStateOf: (b) => botStates.get(b.id) || { state: "sleeping", current_activity: "" },
  getStream: (botId) => streams.get(botId) || null,
  parseInterviewPrompt: () => null,
  parseSecretPrompt: () => null,
  parseUserAlert: () => null,
  state: {
    pods: [pod],
    selectedBotId: "bot-1",
    openGroups: new Set(),
    openThoughts: new Set(),
    tallDrawers: false,
  },
};
sandbox.window = sandbox;
sandbox.self = sandbox;
sandbox.globalThis = sandbox;

vm.createContext(sandbox);
vm.runInContext(process.env.MARKED_JS, sandbox);
vm.runInContext(process.env.ESC_SECTION, sandbox);
vm.runInContext(process.env.MD_SECTION, sandbox);
vm.runInContext(process.env.TTS_REPLY_SECTION, sandbox);
vm.runInContext(process.env.TIMELINE_SECTION, sandbox);
sandbox.configureMarkdown();
assert.ok(sandbox.marked, "vendored marked must initialize in VM");

function countOccurrences(haystack, needle) {
  let n = 0;
  let pos = 0;
  while (true) {
    const idx = haystack.indexOf(needle, pos);
    if (idx < 0) return n;
    n++;
    pos = idx + needle.length;
  }
}

const step1Msg = {
  seq: 2,
  role: "assistant",
  event_type: "assistant_reply",
  content: "Checking the **shader compiler** first.",
  reasoning_content: "HIDDEN_THINK_STEP_1",
  tool_calls: [
    {
      id: "call-1",
      type: "function",
      function: { name: "bash", arguments: JSON.stringify({ command: "glslangValidator shader.frag" }) },
    },
  ],
  created_at: "2026-12-16T06:00:01Z",
};
const tool1Result = {
  seq: 3,
  role: "tool",
  event_type: "tool_result",
  tool_call_id: "call-1",
  content: "exit_code: 0\nshader.frag: OK",
  created_at: "2026-12-16T06:00:02Z",
};
const step2Msg = {
  seq: 4,
  role: "assistant",
  event_type: "assistant_reply",
  content: "Found the \x60vec3\x60 precision issue, patching now.",
  reasoning_content: "HIDDEN_THINK_STEP_2",
  tool_calls: [
    {
      id: "call-2",
      type: "function",
      function: { name: "edit_file", arguments: JSON.stringify({ path: "/workspace/shader.frag" }) },
    },
  ],
  created_at: "2026-12-16T06:00:03Z",
};
const tool2Result = {
  seq: 5,
  role: "tool",
  event_type: "tool_result",
  tool_call_id: "call-2",
  content: "Updated /workspace/shader.frag",
  created_at: "2026-12-16T06:00:04Z",
};
const finalMsg = {
  seq: 6,
  role: "assistant",
  event_type: "assistant_reply",
  content: "Fixed the shader — all checks green.",
  reasoning_content: "HIDDEN_THINK_FINAL",
  created_at: "2026-12-16T06:00:05Z",
};

// 1. Intermediate narration must NOT count as a final assistant reply for TTS / unread notifications.
assert.equal(sandbox.isFinalAssistantReply(step1Msg), false, "tool-calling narration must not trigger TTS final reply check");
assert.equal(sandbox.isUnreadEligibleMessage(step1Msg), false, "tool-calling narration must not trigger unread reply count");
assert.equal(sandbox.isFinalAssistantReply(finalMsg), true, "final non-tool reply remains final");

// 2. In-flight turn with trailing steps:
//    (a) While tool 1 runs (no live stream content yet), note #1 stays visible above .turn-live-box.
botStates.set("bot-1", { state: "running_tool", current_activity: "bash" });
streams.clear();
const inFlightToolHTML = sandbox.renderTimeline(
  bot,
  { messages: [{ seq: 1, role: "user", content: "Fix shader" }, step1Msg] },
  pod
);
assert.ok(inFlightToolHTML.includes("turn-interim-notes"), "in-flight turn must render .turn-interim-notes");
assert.ok(inFlightToolHTML.includes("<strong>shader compiler</strong>"), "note #1 markdown must stay visible while tool runs");
assert.equal(inFlightToolHTML.includes("turn-drawer thought"), false, "openThoughts empty -> thought drawer must NOT render");
assert.ok(inFlightToolHTML.includes("turn-live-box"), "live progress box must remain active while tool runs without live prose");
assert.ok(
  inFlightToolHTML.indexOf("shader compiler") < inFlightToolHTML.indexOf("turn-live-box"),
  "prior commentary must appear chronologically above the active .turn-live-box"
);

//    (b) While step 2 streams live <think> before step 2 prose starts, note #1 STILL persists and live <think> stays in .turn-live-box.
botStates.set("bot-1", { state: "thinking", current_activity: "" });
streams.set("bot-1", { botId: "bot-1", content: "", reasoning: "LIVE_STEP_2_REASONING" });
const inFlightThinkHTML = sandbox.renderTimeline(
  bot,
  { messages: [{ seq: 1, role: "user", content: "Fix shader" }, step1Msg, tool1Result] },
  pod
);
assert.ok(inFlightThinkHTML.includes("<strong>shader compiler</strong>"), "note #1 must remain visible while step 2 thinks");
assert.ok(inFlightThinkHTML.includes("turn-live-box"), "live box remains visible while step 2 streams <think>");
assert.ok(inFlightThinkHTML.includes("LIVE_STEP_2_REASONING"), "live <think> appears in .turn-live-box before prose starts");
assert.equal(inFlightThinkHTML.includes("turn-drawer thought"), false, "thought drawer stays closed");

//    (c) Once step 2 begins streaming prose (hasContent === true), .turn-live-box collapses <think> behind ▸ Thought while note #1 stays above .stream-content.
streams.set("bot-1", { botId: "bot-1", content: "Found the precision issue...", reasoning: "LIVE_STEP_2_REASONING" });
const inFlightProseHTML = sandbox.renderTimeline(
  bot,
  { messages: [{ seq: 1, role: "user", content: "Fix shader" }, step1Msg, tool1Result] },
  pod
);
assert.ok(inFlightProseHTML.includes("<strong>shader compiler</strong>"), "note #1 stays visible while step 2 streams prose");
assert.ok(inFlightProseHTML.includes("Found the precision issue..."), "step 2 live prose renders in .stream-content");
assert.equal(inFlightProseHTML.includes("turn-live-box"), false, "live box hides once prose streaming starts");
assert.equal(inFlightProseHTML.includes("turn-drawer thought"), false, "thought drawer stays collapsed");
assert.equal(inFlightProseHTML.includes("HIDDEN_THINK_STEP_1"), false, "prior <think> hidden once prose starts");
assert.equal(inFlightProseHTML.includes("LIVE_STEP_2_REASONING"), false, "live <think> hidden behind collapsed ▸ Thought once prose starts");
assert.ok(
  inFlightProseHTML.indexOf("shader compiler") < inFlightProseHTML.indexOf("Found the precision issue..."),
  "note #1 renders above step 2 live .stream-content"
);

// 3. Settled multi-step turn with final reply (and reload from history):
botStates.set("bot-1", { state: "sleeping", current_activity: "" });
streams.clear();
const settledThread = {
  messages: [{ seq: 1, role: "user", content: "Fix shader" }, step1Msg, tool1Result, step2Msg, tool2Result, finalMsg],
};
const settledHTML = sandbox.renderTimeline(bot, settledThread, pod);
assert.equal(sandbox.state.openThoughts.size, 0, "openThoughts must remain empty");
assert.ok(settledHTML.includes("turn-chip thought"), "collapsed ▸ Thought chip must render");
assert.equal(settledHTML.includes("turn-drawer thought"), false, "thought drawer must NOT render when openThoughts is empty");
assert.equal(settledHTML.includes("HIDDEN_THINK_STEP_1"), false, "step 1 <think> must stay hidden behind ▸ Thought");
assert.equal(settledHTML.includes("HIDDEN_THINK_STEP_2"), false, "step 2 <think> must stay hidden behind ▸ Thought");
assert.equal(settledHTML.includes("HIDDEN_THINK_FINAL"), false, "final <think> must stay hidden behind ▸ Thought");
assert.ok(settledHTML.includes(">2 steps<"), "Steps chip count must remain 2 tool steps (not inflated by commentary)");

assert.equal(countOccurrences(settledHTML, "shader compiler"), 1, "note #1 must appear exactly once without duplication");
assert.equal(countOccurrences(settledHTML, "<code>vec3</code>"), 1, "note #2 must appear exactly once without duplication");
assert.equal(countOccurrences(settledHTML, "Fixed the shader"), 1, "final reply must appear once");

const idxNote1 = settledHTML.indexOf("shader compiler");
const idxNote2 = settledHTML.indexOf("<code>vec3</code>");
const idxFinal = settledHTML.indexOf("Fixed the shader");
assert.ok(idxNote1 > 0 && idxNote2 > idxNote1 && idxFinal > idxNote2, "note #1 -> note #2 -> final reply must render in chronological order");

// 4. Activity-only strip (turn ended on tool call / complete_task / waiting on ask_questions without final reply):
const actOnlyHTML = sandbox.renderActivityStrip(
  [{ msg: step1Msg }, { msg: tool1Result }, { msg: step2Msg }],
  { inFlight: false, botId: "bot-1" }
);
assert.ok(actOnlyHTML.includes("msg assistant activity-only"), "renders activity-only turn container");
assert.ok(actOnlyHTML.includes("<strong>shader compiler</strong>"), "note #1 visible in activity-only strip");
assert.ok(actOnlyHTML.includes("<code>vec3</code>"), "note #2 visible in activity-only strip");
assert.ok(actOnlyHTML.indexOf("shader compiler") < actOnlyHTML.indexOf("<code>vec3</code>"), "notes ordered in activity-only strip");
assert.equal(actOnlyHTML.includes("turn-drawer thought"), false, "thought drawer NOT rendered in activity-only strip");
assert.equal(actOnlyHTML.includes("HIDDEN_THINK_STEP_1"), false, "reasoning hidden in activity-only strip");
assert.equal(actOnlyHTML.includes("HIDDEN_THINK_STEP_2"), false, "reasoning hidden in activity-only strip");

// 5. Whitespace-only or empty intermediate content produces NO empty commentary block or entry:
const wsStepA = {
  seq: 10,
  role: "assistant",
  content: "   \n\t  ",
  reasoning_content: "WS_THINK",
  tool_calls: [{ id: "ws-1", type: "function", function: { name: "bash", arguments: '{"command":"pwd"}' } }],
};
const wsStepB = {
  seq: 11,
  role: "assistant",
  content: "",
  tool_calls: [{ id: "ws-2", type: "function", function: { name: "bash", arguments: '{"command":"ls"}' } }],
};
const wsSteps = [{ msg: wsStepA }, { msg: wsStepB }];
const wsTurnHTML = sandbox.renderAssistantTurn({ seq: 12, role: "assistant", content: "Done." }, wsSteps, "bot-1");
assert.equal(wsTurnHTML.includes("turn-interim-notes"), false, "whitespace-only content must not emit .turn-interim-notes");
assert.equal(wsTurnHTML.includes("turn-interim-note"), false, "whitespace-only content must not emit .turn-interim-note");
const wsActHTML = sandbox.renderActivityStrip(wsSteps, { inFlight: false, botId: "bot-1" });
assert.equal(wsActHTML.includes("turn-interim-notes"), false, "whitespace-only activity strip must not emit .turn-interim-notes");
const wsEntries = sandbox.buildActivityEntries(wsSteps);
assert.equal(wsEntries.some((e) => e.kind === "commentary"), false, "whitespace-only content must not produce commentary step entries");

// 6. Steps drawer (buildActivityEntries / buildPairedSteps) preserves chronological commentary & escapes XSS:
const multiSteps = [{ msg: step1Msg }, { msg: tool1Result }, { msg: step2Msg }, { msg: tool2Result }];
const entries = sandbox.buildActivityEntries(multiSteps);
assert.deepEqual(
  [...entries.map((e) => e.kind)],
  ["thought", "commentary", "tool", "thought", "commentary", "tool"],
  "buildActivityEntries must preserve thought -> commentary -> tool order across multi-step turns"
);
assert.equal(entries[1].text, "Checking the **shader compiler** first.");
assert.equal(entries[4].text, "Found the \x60vec3\x60 precision issue, patching now.");

// Opening ▸ Steps renders commentary entries in chronological order inside the drawer while ▸ Thought stays closed:
sandbox.state.openGroups.add("act:bot-1:2");
const stepsOpenHTML = sandbox.renderTimeline(bot, settledThread, pod);
sandbox.state.openGroups.clear();
assert.ok(stepsOpenHTML.includes("turn-drawer steps activity-strip"), "Steps drawer opened");
assert.equal(stepsOpenHTML.includes("turn-drawer thought"), false, "Thought drawer stays closed when only Steps is opened");
const drawerSlice = stepsOpenHTML.slice(
  stepsOpenHTML.indexOf("turn-drawer steps"),
  stepsOpenHTML.indexOf("turn-interim-notes")
);
assert.ok(
  drawerSlice.indexOf("HIDDEN_THINK_STEP_1") < drawerSlice.indexOf("shader compiler") &&
    drawerSlice.indexOf("shader compiler") < drawerSlice.indexOf("glslangValidator") &&
    drawerSlice.indexOf("glslangValidator") < drawerSlice.indexOf("HIDDEN_THINK_STEP_2") &&
    drawerSlice.indexOf("HIDDEN_THINK_STEP_2") < drawerSlice.indexOf("<code>vec3</code>") &&
    drawerSlice.indexOf("<code>vec3</code>") < drawerSlice.indexOf("/workspace/shader.frag"),
  "Steps drawer must render thoughts, commentary, and tool calls in exact chronological order"
);

// XSS escaping check across inline commentary AND Steps drawer (under both marked and mdFallback):
const xssStep = {
  seq: 20,
  role: "assistant",
  content: 'Inspecting <script>alert("xss")</script> and <img src=x onerror=alert(1)> and [click](javascript:alert(2))',
  reasoning_content: '<script>alert("think")</script>',
  tool_calls: [{ id: "xss-1", type: "function", function: { name: "bash", arguments: '{"command":"echo ok"}' } }],
};
for (const mode of ["marked", "fallback"]) {
  const savedMarked = sandbox.marked;
  if (mode === "fallback") sandbox.marked = null;
  try {
    sandbox.state.openGroups.add("act:bot-1:20");
    const xssTurnHTML = sandbox.renderAssistantTurn({ seq: 21, role: "assistant", content: "Safe final." }, [{ msg: xssStep }], "bot-1");
    const xssStripHTML = sandbox.renderActivityStrip([{ msg: xssStep }], { inFlight: false, botId: "bot-1" });
    sandbox.state.openGroups.clear();
    for (const [label, h] of [
      [mode + ":turn", xssTurnHTML],
      [mode + ":strip", xssStripHTML],
    ]) {
      assert.equal(h.includes("<script>"), false, label + " leaked raw <script>: " + h);
      assert.equal(h.includes("<img src=x"), false, label + " leaked raw <img>: " + h);
      assert.equal(/onerror\s*=/i.test(h.replace(/&lt;[\s\S]*?&gt;/g, "")), false, label + " leaked onerror handler: " + h);
      assert.equal(/href\s*=\s*["']javascript:/i.test(h), false, label + " leaked javascript: href: " + h);
      assert.ok(h.includes("&lt;script&gt;"), label + " must HTML-escape <script> tags");
    }
  } finally {
    sandbox.marked = savedMarked;
  }
}
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(
		os.Environ(),
		"MARKED_JS="+markedJS,
		"ESC_SECTION="+escSection,
		"MD_SECTION="+mdSection,
		"TTS_REPLY_SECTION="+ttsReplySection,
		"TIMELINE_SECTION="+timelineSection,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("PersistIntermediateAssistantCommentary VM test failed: %v\n%s", err, string(out))
	}
}

func TestTTSSpeakToneAndSpokenHistoryReplayVM(t *testing.T) {
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for TTS tone VM test")
	}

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
	appJS := getAsset("/app.js")
	css := getAsset("/styles.css")

	if !strings.Contains(css, ".speech-log-tone") {
		t.Error("styles.css missing .speech-log-tone rule")
	}
	// Ensure no static tone setting was added to Bot Settings modal.
	if strings.Contains(appJS, `name="tts_tone"`) || strings.Contains(appJS, "bot-tts-tone-select") {
		t.Fatal("app.js must not add a static tts_tone selector in Bot Settings")
	}

	sliceSection := func(startMarker, endMarker string) string {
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

	timelineSection := sliceSection("const WORD_PAUSE_WEIGHT_SMALL =", "function finalizeSpeechFrame(tl, energy, count)")
	playbackSection := sliceSection("async function playTtsItem(item)", "function purgeSpeechHistoryForPod(podId)")
	twaSection := sliceSection("let twaNativeTtsAvailable = false;", "function syncTwaPttArm()")
	sseSection := sliceSection("function handleTtsSpeakEvent(ev)", "function handleMessageCreated(ev)")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

const speakRequests = [];
const timelinesSeen = [];
const bot = {
  id: "bot-1",
  pod_id: "pod-1",
  name: "caramel-bot",
  display_name: "Caramel Bot",
  tts_enabled: true,
  tts_voice: "caramel-2-female",
  avatar_head: "ratchet",
  avatar_config: "",
};
const pod = { id: "pod-1", encrypted: false, locked: false, bots: [bot] };

const ttsAutoSpokenSet = new Set();
const sandbox = {
  AbortController,
  Date,
  Set,
  Map,
  Promise,
  Number,
  String,
  Boolean,
  Array,
  Math,
  JSON,
  encodeURIComponent,
  setTimeout,
  clearTimeout,
  document: {
    hidden: false,
    querySelector: () => null,
  },
  audioChannel: null,
  sseRestoring: false,
  lastClaimedAt: 0,
  avatarTvPopped: false,
  twaMessagePort: null,
  ttsAutoSpokenSet,
  rememberTtsSpoken: (k) => ttsAutoSpokenSet.add(k),
  ttsPlayer: {
    ctx: { state: "running" },
    queue: [],
    current: null,
    speaking: false,
    nativeSpeaking: false,
    currentLabel: "",
    currentSummary: "",
    speakingSince: 0,
    analyserSeenSignal: 0,
    utteranceId: 0,
    timeline: null,
    abortController: null,
    activeSources: new Set(),
  },
  state: {
    sse: "open",
    syncingOnResume: false,
    selectedBotId: "bot-1",
    pods: [pod],
    speechHistory: new Map(),
    speechHistoryModalBotId: "",
    lastInterruptedCaptionByBot: new Map(),
  },
  esc: (s) => String(s ?? "").replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;"),
  escAttr: (s) => String(s ?? "").replace(/"/g, "&quot;"),
  fmtFullWhen: (iso) => String(iso || ""),
  fmtShortWhen: () => "12:00",
  findBot: (id) => (id === "bot-1" ? bot : null),
  findPodForBot: (id) => (id === "bot-1" ? pod : null),
  isPodLocked: () => false,
  ssePodLocked: () => false,
  ttsServerEnabled: () => true,
  isMultiTileActive: () => false,
  isPrimaryAudioTab: () => true,
  claimPrimaryAudioTab: () => {},
  demoteThisAudioTab: () => {},
  ensureTtsContext: async () => ({ state: "running" }),
  unlockTtsAudioContext: () => {},
  notifyTtsUnlocked: () => {},
  clearAvatarTvPopTimer: () => {},
  normalizeAvatarHead: (h) => h || "ratchet",
  syncAvatarTVMeta: () => {},
  updateTtsSpeakingPill: () => {
    if (sandbox.ttsPlayer.speaking && sandbox.ttsPlayer.timeline) {
      timelinesSeen.push({
        summary: sandbox.ttsPlayer.currentSummary,
        words: [...sandbox.ttsPlayer.timeline.wordTexts],
      });
    }
  },
  toast: (msg) => { throw new Error("unexpected toast: " + msg); },
  streamPcmChunks: async () => {},
  api: async (url) => {
    if (url.startsWith("/api/bots/bot-1/speech")) {
      return {
        has_more: false,
        events: [
          {
            id: 10,
            bot_id: "bot-1",
            pod_id: "pod-1",
            text: "Neutral update.",
            voice: "caramel-2-female",
            tone: "normal",
            phase: "opening",
            seq: 1,
            created_at: new Date().toISOString(),
          },
          {
            id: 11,
            bot_id: "bot-1",
            pod_id: "pod-1",
            text: "Hmm, <p:500> let me check twenty-four logs.",
            voice: "caramel-2-male",
            tone: "thinking",
            phase: "followup",
            seq: 2,
            created_at: new Date().toISOString(),
          },
        ],
      };
    }
    return {};
  },
  fetch: async (url, opts) => {
    speakRequests.push({ url, method: opts.method, body: JSON.parse(opts.body) });
    return { ok: true, status: 200 };
  },
};

vm.createContext(sandbox);
vm.runInContext(process.env.TIMELINE_SECTION, sandbox);
vm.runInContext(process.env.TWA_SECTION, sandbox);
vm.runInContext(process.env.PLAYBACK_SECTION, sandbox);
vm.runInContext(process.env.SSE_SECTION, sandbox);

(async () => {
  // 1. Live tts_speak SSE event with tone: "happy" and <p:500> pause hint forwards tone & intact text to POST /api/tts/speak,
  //    while stripping <p:500> from the visible caption & timeline words.
  const nowISO = new Date().toISOString();
  sandbox.handleTtsSpeakEvent({
    type: "tts_speak",
    pod_id: "pod-1",
    bot_id: "bot-1",
    payload: {
      id: 1,
      text: "Great news! <p:500> All twenty-four checks passed.",
      voice: "caramel-2-female",
      tone: "happy",
      phase: "opening",
      seq: 5,
      ts: nowISO,
    },
  });
  await new Promise((r) => setTimeout(r, 80));

  assert.equal(speakRequests.length, 1, "expected 1 POST /api/tts/speak for live SSE");
  assert.equal(speakRequests[0].url, "/api/tts/speak");
  assert.deepEqual(speakRequests[0].body, {
    text: "Great news! <p:500> All twenty-four checks passed.",
    voice: "caramel-2-female",
    tone: "happy",
  });
  assert.equal(timelinesSeen.length >= 1, true, "expected active timeline snapshot");
  assert.equal(timelinesSeen[0].summary, "Great news! All twenty-four checks passed.");
  assert.equal(timelinesSeen[0].words.some((w) => w.includes("<p:")), false, "timeline words must not contain <p:500>");

  // 2. Live tts_speak SSE event without tone omits tone from POST /api/tts/speak payload.
  sandbox.handleTtsSpeakEvent({
    type: "tts_speak",
    pod_id: "pod-1",
    bot_id: "bot-1",
    payload: {
      id: 2,
      text: "Routine status.",
      voice: "caramel-2-female",
      phase: "followup",
      seq: 6,
      ts: new Date().toISOString(),
    },
  });
  await new Promise((r) => setTimeout(r, 80));
  assert.equal(speakRequests.length, 2);
  assert.equal("tone" in speakRequests[1].body, false, "empty tone must be omitted from POST /api/tts/speak");

  // 3. Spoken History loads backend events, renders muted .speech-log-tone badge ONLY for non-normal tones,
  //    hides raw <p:500> in row display text, and forwards tone + raw text on replay click!
  await sandbox.loadSpeechHistory("bot-1", { force: true });
  const bucket = sandbox.state.speechHistory.get("bot-1");
  const listHTML = sandbox.renderSpeechLogListHTML("bot-1", bucket);

  assert.equal(listHTML.includes('<span class="speech-log-tone">happy</span>'), true, "happy tone badge should render");
  assert.equal(listHTML.includes('<span class="speech-log-tone">thinking</span>'), true, "thinking tone badge should render");
  assert.equal(listHTML.includes('<span class="speech-log-tone">normal</span>'), false, "normal tone badge must not render");
  assert.equal(listHTML.includes("&lt;p:500&gt;"), false, "Spoken History row display text must strip <p:500>");
  assert.equal(listHTML.includes("Hmm, let me check twenty-four logs."), true);

  // Replay the live "happy" entry (id:1) and the loaded "thinking" entry (id:11).
  sandbox.auditionSpeechFromEl({ dataset: { botId: "bot-1", speechKey: "id:1" } });
  await new Promise((r) => setTimeout(r, 40));
  assert.equal(speakRequests.length, 3);
  assert.deepEqual(speakRequests[2].body, {
    text: "Great news! <p:500> All twenty-four checks passed.",
    voice: "caramel-2-female",
    tone: "happy",
  });

  sandbox.auditionSpeechFromEl({ dataset: { botId: "bot-1", speechKey: "id:11" } });
  await new Promise((r) => setTimeout(r, 40));
  assert.equal(speakRequests.length, 4);
  assert.deepEqual(speakRequests[3].body, {
    text: "Hmm, <p:500> let me check twenty-four logs.",
    voice: "caramel-2-male",
    tone: "thinking",
  });

  // 4. Pause-only cues ("<p:500>") are ignored cleanly (never rendered as literal "<p:500>" or spoken).
  const countBeforePauseOnly = bucket.events.length;
  sandbox.handleTtsSpeakEvent({
    type: "tts_speak",
    pod_id: "pod-1",
    bot_id: "bot-1",
    payload: {
      id: 99,
      text: " <p:200> <p:500> ",
      voice: "caramel-2-female",
      tone: "thinking",
      phase: "opening",
      seq: 99,
      ts: new Date().toISOString(),
    },
  });
  await new Promise((r) => setTimeout(r, 40));
  assert.equal(speakRequests.length, 4, "pause-only SSE must not trigger POST /api/tts/speak");
  assert.equal(bucket.events.length, countBeforePauseOnly, "pause-only SSE must not pollute Spoken History");
  assert.equal(
    sandbox.renderSpeechLogRowHTML("bot-1", { id: 100, text: "<p:500>", voice: "caramel-2-female", tone: "thinking", created_at: nowISO }).includes("&lt;p:500&gt;"),
    false,
    "renderSpeechLogRowHTML must never fall back to raw <p:500>"
  );

  // 5. Android TWA handleTwaNativeTtsState strips <p:500> from echoed msg.text before populating currentSummary / timeline.
  sandbox.handleTwaNativeTtsState({
    speaking: true,
    botId: "bot-1",
    text: "Hold on, <p:500> checking twenty-four items.",
  });
  assert.equal(sandbox.ttsPlayer.currentSummary, "Hold on, checking twenty-four items.");
  assert.equal(sandbox.ttsPlayer.timeline.wordTexts.some((w) => w.includes("<p:")), false);
  sandbox.handleTwaNativeTtsState({ speaking: false, botId: "bot-1" });

  // 6. Cross-turn seq=0 interim phrase dedupe keys by payload.id (>0): identical ID is
  //    deduplicated, while the same interim phrase in a later turn (new ID, seq=0) plays!
  const beforeInterimCount = speakRequests.length;
  const interimTs = new Date().toISOString();
  sandbox.handleTtsSpeakEvent({
    type: "tts_speak",
    pod_id: "pod-1",
    bot_id: "bot-1",
    payload: {
      id: 201,
      text: "Checking the logs now.",
      voice: "caramel-2-female",
      tone: "thinking",
      phase: "interim",
      seq: 0,
      ts: interimTs,
    },
  });
  // Duplicate SSE delivery of id=201 must be suppressed.
  sandbox.handleTtsSpeakEvent({
    type: "tts_speak",
    pod_id: "pod-1",
    bot_id: "bot-1",
    payload: {
      id: 201,
      text: "Checking the logs now.",
      voice: "caramel-2-female",
      tone: "thinking",
      phase: "interim",
      seq: 0,
      ts: interimTs,
    },
  });
  await new Promise((r) => setTimeout(r, 60));
  assert.equal(speakRequests.length, beforeInterimCount + 1, "duplicate payload.id must speak once");

  // Later turn repeats the exact same seq=0 interim phrase with a new persisted id=202.
  sandbox.handleTtsSpeakEvent({
    type: "tts_speak",
    pod_id: "pod-1",
    bot_id: "bot-1",
    payload: {
      id: 202,
      text: "Checking the logs now.",
      voice: "caramel-2-female",
      tone: "thinking",
      phase: "interim",
      seq: 0,
      ts: new Date().toISOString(),
    },
  });
  await new Promise((r) => setTimeout(r, 60));
  assert.equal(speakRequests.length, beforeInterimCount + 2, "new payload.id with repeated seq=0 interim text must play");
  assert.deepEqual(speakRequests[speakRequests.length - 1].body, {
    text: "Checking the logs now.",
    voice: "caramel-2-female",
    tone: "thinking",
  });

  // 7. pruneStaleTtsQueue retains unlockedAtEnqueue Chatty cues (interim + final wrap-up)
  //    waiting >15s behind active speech, while expiring locked-context backlog >15s old.
  const nowMs = Date.now();
  sandbox.ttsPlayer.queue = [
    {
      kind: "direct",
      botId: "bot-1",
      podId: "pod-1",
      phase: "interim",
      text: "Unlocked interim cue waiting behind playback.",
      enqueuedAt: nowMs - 45000,
      eventTs: nowMs - 45000,
      unlockedAtEnqueue: true,
    },
    {
      kind: "direct",
      botId: "bot-1",
      podId: "pod-1",
      phase: "followup",
      text: "Unlocked final wrap-up waiting behind playback.",
      enqueuedAt: nowMs - 40000,
      eventTs: nowMs - 40000,
      unlockedAtEnqueue: true,
    },
    {
      kind: "direct",
      botId: "bot-1",
      podId: "pod-1",
      phase: "interim",
      text: "Locked autoplay-blocked stale backlog cue.",
      enqueuedAt: nowMs - 20000,
      eventTs: nowMs - 20000,
      unlockedAtEnqueue: false,
    },
  ];
  sandbox.pruneStaleTtsQueue();
  assert.deepEqual(
    sandbox.ttsPlayer.queue.map((q) => q.text),
    [
      "Unlocked interim cue waiting behind playback.",
      "Unlocked final wrap-up waiting behind playback.",
    ],
    "unlocked queued Chatty cues must survive >15s playback wait while locked >15s cues expire"
  );
  sandbox.pruneStaleTtsQueue({ dropAllAuto: true });
  assert.equal(sandbox.ttsPlayer.queue.length, 0, "dropAllAuto must still clear unlocked items on disconnect/hide");

  // Also verify enqueueTtsCue records unlockedAtEnqueue=false while AudioContext is suspended,
  // and ttsPump's post-unlock prune drops >15s pre-unlock backlog while promoting surviving items.
  sandbox.ttsPlayer.ctx = { state: "suspended" };
  let unlockGate;
  sandbox.ensureTtsContext = () => new Promise((resolve) => { unlockGate = resolve; });
  sandbox.handleTtsSpeakEvent({
    type: "tts_speak",
    pod_id: "pod-1",
    bot_id: "bot-1",
    payload: { id: 203, text: "Fresh pre-unlock cue one.", voice: "caramel-2-female", phase: "interim", seq: 0, ts: new Date().toISOString() },
  });
  sandbox.handleTtsSpeakEvent({
    type: "tts_speak",
    pod_id: "pod-1",
    bot_id: "bot-1",
    payload: { id: 204, text: "Fresh pre-unlock cue two.", voice: "caramel-2-female", phase: "followup", seq: 0, ts: new Date().toISOString() },
  });
  assert.equal(sandbox.ttsPlayer.queue.length, 2);
  assert.equal(sandbox.ttsPlayer.queue[0].unlockedAtEnqueue, false);
  assert.equal(sandbox.ttsPlayer.queue[1].unlockedAtEnqueue, false);
  // Age the first item past 15s while waiting on user gesture unlock; keep the second fresh.
  sandbox.ttsPlayer.queue[0].eventTs = Date.now() - 25000;
  sandbox.ttsPlayer.queue[0].enqueuedAt = Date.now() - 25000;
  const beforeUnlockSpeak = speakRequests.length;
  sandbox.ttsPlayer.ctx = { state: "running" };
  unlockGate(sandbox.ttsPlayer.ctx);
  await new Promise((r) => setTimeout(r, 60));
  assert.equal(speakRequests.length, beforeUnlockSpeak + 1, "only the fresh pre-unlock cue must play after unlock");
  assert.equal(speakRequests[speakRequests.length - 1].body.text, "Fresh pre-unlock cue two.");

  // 8. Multi-cue Chatty turn arriving while ttsPump / ttsPlayer.speaking is active:
  //    (a) Cold page load (ttsPlayer.ctx === null on Cue #1), ensureTtsContext unlocks to "running",
  //        and Cues #2..#9 arrive while Cue #1 is speaking (and during syncingOnResume + desktop
  //        tab visibility resume). Every queued cue keeps unlockedAtEnqueue=true (10-min TTL) and
  //        survives >15s wait + pruneTtsQueueOnVisibilityResume(5000, false).
  sandbox.ttsPlayer.ctx = null;
  let releaseFirstCueFetch;
  const origFetch = sandbox.fetch;
  let heldFirst = false;
  sandbox.fetch = async (url, opts) => {
    speakRequests.push({ url, method: opts.method, body: JSON.parse(opts.body) });
    if (!heldFirst) {
      heldFirst = true;
      await new Promise((resolve) => { releaseFirstCueFetch = resolve; });
    }
    return { ok: true, status: 200 };
  };
  sandbox.ensureTtsContext = async () => {
    const runningCtx = { state: "running" };
    sandbox.ttsPlayer.ctx = runningCtx;
    return runningCtx;
  };

  const beforeBurstSpeak = speakRequests.length;
  sandbox.handleTtsSpeakEvent({
    type: "tts_speak",
    pod_id: "pod-1",
    bot_id: "bot-1",
    payload: { id: 301, text: "Chatty burst cue 1.", voice: "caramel-2-female", phase: "interim", seq: 0, ts: new Date().toISOString() },
  });
  await new Promise((r) => setTimeout(r, 20));
  assert.equal(sandbox.ttsPlayer.speaking, true, "Cue 1 should now be actively speaking/fetching");
  assert.equal(sandbox.isActivelyPumpingLiveTts(), true, "isActivelyPumpingLiveTts must be true while speaking on running ctx");

  for (let n = 2; n <= 8; n++) {
    sandbox.handleTtsSpeakEvent({
      type: "tts_speak",
      pod_id: "pod-1",
      bot_id: "bot-1",
      payload: { id: 300 + n, text: "Chatty burst cue " + n + ".", voice: "caramel-2-female", phase: "interim", seq: 0, ts: new Date().toISOString() },
    });
  }
  sandbox.state.syncingOnResume = true;
  sandbox.handleTtsSpeakEvent({
    type: "tts_speak",
    pod_id: "pod-1",
    bot_id: "bot-1",
    payload: { id: 309, text: "Chatty burst cue 9 final.", voice: "caramel-2-female", phase: "followup", seq: 0, ts: new Date().toISOString() },
  });
  sandbox.state.syncingOnResume = false;

  assert.equal(sandbox.ttsPlayer.queue.length, 8, "Cues 2..9 must all be queued behind Cue 1");
  for (const q of sandbox.ttsPlayer.queue) {
    assert.equal(q.unlockedAtEnqueue, true, "Cue enqueued with running ctx must have unlockedAtEnqueue=true: " + q.text);
    // Simulate waiting 45s (>15s TTS_LIVE_MAX_AGE_MS) behind earlier Chatty cues.
    q.eventTs = Date.now() - 45000;
    q.enqueuedAt = Date.now() - 45000;
  }

  // (b) Desktop tab visibility resume (hiddenMs >= 2000, sseStale === false) while live audio is
  //     actively pumping with ctx.state === "running" MUST preserve the active queue!
  assert.equal(
    sandbox.pruneTtsQueueOnVisibilityResume(5000, false),
    false,
    "active desktop WebAudio playback must not drop queued Chatty cues on tab visibility resume"
  );
  assert.equal(sandbox.ttsPlayer.queue.length, 8, "all 8 queued cues must survive desktop tab resume");

  // (c) Hidden tab + suspended AudioContext (e.g. mobile lock screen mid-playback while speaking === true):
  //     incoming SSE cues MUST return early and never pile up with unlockedAtEnqueue=true!
  sandbox.document.hidden = true;
  sandbox.ttsPlayer.ctx = { state: "suspended" };
  assert.equal(sandbox.isActivelyPumpingLiveTts(), false, "suspended ctx must never report actively pumping live TTS");
  sandbox.handleTtsSpeakEvent({
    type: "tts_speak",
    pod_id: "pod-1",
    bot_id: "bot-1",
    payload: { id: 350, text: "Hidden suspended cue must not queue.", voice: "caramel-2-female", phase: "interim", seq: 0, ts: new Date().toISOString() },
  });
  assert.equal(sandbox.ttsPlayer.queue.length, 8, "hidden + suspended cue must be rejected even while speaking === true");
  sandbox.document.hidden = false;
  sandbox.ttsPlayer.ctx = { state: "running" };

  releaseFirstCueFetch();
  await new Promise((r) => setTimeout(r, 120));

  assert.equal(speakRequests.length - beforeBurstSpeak, 9, "All 9 Chatty burst cues must play without any 15s expiry drop");
  for (let n = 1; n <= 9; n++) {
    const wantText = n === 9 ? "Chatty burst cue 9 final." : "Chatty burst cue " + n + ".";
    assert.equal(speakRequests[beforeBurstSpeak + n - 1].body.text, wantText);
  }

  // (d) Inter-cue 25ms lastClaimedAt gap (speaking === false, ttsPumpUnlocked === true, ctx.state === "running"):
  //     isActivelyPumpingLiveTts() stays true so syncingOnResume / visibilitychange preserves the queue!
  sandbox.lastClaimedAt = Date.now();
  sandbox.handleTtsSpeakEvent({
    type: "tts_speak",
    pod_id: "pod-1",
    bot_id: "bot-1",
    payload: { id: 360, text: "Inter-cue gap cue.", voice: "caramel-2-female", phase: "interim", seq: 0, ts: new Date().toISOString() },
  });
  await new Promise((r) => setTimeout(r, 5)); // inside the 25ms lastClaimedAt sleep before speaking=true
  assert.equal(sandbox.ttsPlayer.speaking, false, "pump should still be in 25ms lastClaimedAt yield");
  assert.equal(sandbox.isActivelyPumpingLiveTts(), true, "ttsPumpUnlocked + running ctx must keep isActivelyPumpingLiveTts true during inter-cue yield");
  assert.equal(sandbox.pruneTtsQueueOnVisibilityResume(5000, false), false, "inter-cue yield must preserve queued item on desktop visibility resume");
  assert.equal(sandbox.ttsPlayer.queue.length, 1);
  await new Promise((r) => setTimeout(r, 60));
  sandbox.lastClaimedAt = 0;

  // (e) Re-suspended AudioContext between Cue A and Cue B:
  //     ttsPump MUST reset ttsPumpUnlocked=false before awaiting ensureTtsContext() on iteration 2,
  //     so cues arriving while re-suspended get unlockedAtEnqueue=false (15s TTL, NOT 10-min TTL),
  //     and pruneTtsQueueOnVisibilityResume / stopTtsPlayback drop suspended backlog cleanly!
  let holdCueA;
  let reUnlockGate;
  let fetchCountReSuspend = 0;
  sandbox.fetch = async (url, opts) => {
    fetchCountReSuspend++;
    speakRequests.push({ url, method: opts.method, body: JSON.parse(opts.body) });
    if (fetchCountReSuspend === 1) {
      await new Promise((resolve) => { holdCueA = resolve; });
    }
    return { ok: true, status: 200 };
  };
  let ensureCalls = 0;
  sandbox.ensureTtsContext = () => {
    ensureCalls++;
    if (ensureCalls === 1) {
      sandbox.ttsPlayer.ctx = { state: "running" };
      return Promise.resolve(sandbox.ttsPlayer.ctx);
    }
    // Iteration 2: AudioContext was suspended! Block waiting for user unlock.
    return new Promise((resolve) => { reUnlockGate = resolve; });
  };

  sandbox.handleTtsSpeakEvent({
    type: "tts_speak",
    pod_id: "pod-1",
    bot_id: "bot-1",
    payload: { id: 370, text: "Re-suspend cue A.", voice: "caramel-2-female", phase: "interim", seq: 0, ts: new Date().toISOString() },
  });
  await new Promise((r) => setTimeout(r, 15));
  sandbox.handleTtsSpeakEvent({
    type: "tts_speak",
    pod_id: "pod-1",
    bot_id: "bot-1",
    payload: { id: 371, text: "Re-suspend cue B.", voice: "caramel-2-female", phase: "interim", seq: 0, ts: new Date().toISOString() },
  });
  // AudioContext suspends before Cue A finishes; release Cue A so ttsPump loops to iteration 2 and parks at ensureTtsContext().
  sandbox.ttsPlayer.ctx = { state: "suspended" };
  holdCueA();
  await new Promise((r) => setTimeout(r, 20));
  assert.equal(sandbox.ttsPlayer.speaking, false);
  assert.equal(sandbox.isActivelyPumpingLiveTts(), false, "ttsPumpUnlocked must be reset to false while parked at iteration 2 ensureTtsContext()");

  // Cue C arrives while parked on re-suspended ensureTtsContext(): MUST have unlockedAtEnqueue=false!
  sandbox.handleTtsSpeakEvent({
    type: "tts_speak",
    pod_id: "pod-1",
    bot_id: "bot-1",
    payload: { id: 372, text: "Re-suspend cue C while parked.", voice: "caramel-2-female", phase: "interim", seq: 0, ts: new Date().toISOString() },
  });
  const cueC = sandbox.ttsPlayer.queue.find((q) => q.text === "Re-suspend cue C while parked.");
  assert.ok(cueC, "Cue C should be queued pending unlock");
  assert.equal(cueC.unlockedAtEnqueue, false, "Cue C arriving while re-suspended must NOT get unlockedAtEnqueue=true");

  // Visibility resume after >=2s with suspended ctx (or stale SSE even with running ctx) MUST drop all queued auto items!
  assert.equal(sandbox.pruneTtsQueueOnVisibilityResume(5000, false), true, "suspended ctx on visibility resume must drop queued backlog");
  assert.equal(sandbox.ttsPlayer.queue.length, 0);

  // Unblock parked pump cleanly, verify stale-SSE visibility prune and stopTtsPlayback reset.
  reUnlockGate(null);
  await new Promise((r) => setTimeout(r, 20));
  sandbox.ttsPlayer.ctx = { state: "running" };
  sandbox.ttsPlayer.queue = [{ kind: "direct", botId: "bot-1", podId: "pod-1", text: "Stale SSE item.", enqueuedAt: Date.now(), eventTs: Date.now(), unlockedAtEnqueue: true }];
  assert.equal(sandbox.pruneTtsQueueOnVisibilityResume(100, true), true, "sseStale=true must drop auto queue even when hiddenMs < 2000");
  assert.equal(sandbox.ttsPlayer.queue.length, 0);
  sandbox.stopTtsPlayback({ clearQueue: true });
  assert.equal(sandbox.isActivelyPumpingLiveTts(), false);
  sandbox.fetch = origFetch;
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(
		os.Environ(),
		"TIMELINE_SECTION="+timelineSection,
		"TWA_SECTION="+twaSection,
		"PLAYBACK_SECTION="+playbackSection,
		"SSE_SECTION="+sseSection,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("TestTTSSpeakToneAndSpokenHistoryReplayVM failed: %v\n%s", err, string(out))
	}
}

func TestContextMenuAndWorkspaceContextMenuScrollIsolationVM(t *testing.T) {
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for context menu scroll isolation VM test")
	}

	h := Handler()
	req := httptest.NewRequest(http.MethodGet, "/app.js", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js: status = %d", rec.Code)
	}
	appJS := rec.Body.String()

	sliceSection := func(startMarker, endMarker string) string {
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

	escSection := sliceSection("const ESC_MAP =", "function num(")
	roleSection := sliceSection("function isPodOwner(pod)", "function parsePodAptPackagesInput(text)")
	ctxMenuSection := sliceSection("let contextMenu = null;", "function upsertBotOrTaskInPods(")
	botMenuSection := sliceSection("function openBotMenu(trigger, point = null)", "function reportAvatarShader(result)")
	wsConstsSection := sliceSection("const WS_DRAG_MIME =", "const POD_DRAG_MIME =")
	wsStateSection := sliceSection("function getWsState(podId)", "function resolveWorkspaceRelative(filePath, rel)")
	dragPredsSection := sliceSection("function hasWsPathDrag(e)", "function resolveWorkspaceUploadTargetDir(e, ws)")
	wsOpsSection := sliceSection("// ---- Workspace multi-select, context menu, modals & drag-move", "function wireWorkspaceDragDrop()")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

function createEventHub() {
  const map = new Map();
  const keyOf = (type, capture) => type + ":" + Boolean(capture);
  return {
    addEventListener(type, fn, opts) {
      const cap = typeof opts === "boolean" ? opts : Boolean(opts && opts.capture);
      const k = keyOf(type, cap);
      if (!map.has(k)) map.set(k, []);
      const list = map.get(k);
      if (!list.includes(fn)) list.push(fn);
    },
    removeEventListener(type, fn, opts) {
      const cap = typeof opts === "boolean" ? opts : Boolean(opts && opts.capture);
      const k = keyOf(type, cap);
      const list = map.get(k);
      if (!list) return;
      const idx = list.indexOf(fn);
      if (idx >= 0) list.splice(idx, 1);
    },
    dispatch(type, eventInit = {}) {
      const ev = Object.assign(
        {
          type,
          defaultPrevented: false,
          propagationStopped: false,
          preventDefault() { this.defaultPrevented = true; },
          stopPropagation() { this.propagationStopped = true; },
        },
        eventInit
      );
      for (const cap of [true, false]) {
        const list = [...(map.get(keyOf(type, cap)) || [])];
        for (const fn of list) {
          fn(ev);
          if (ev.propagationStopped) return ev;
        }
      }
      return ev;
    },
    listenerCount(type, capture) {
      return (map.get(keyOf(type, capture)) || []).length;
    },
  };
}

const docHub = createEventHub();
const winHub = createEventHub();

let docElement = null;
let bodyEl = null;

function makeEl(tag, opts = {}) {
  const classes = new Set(String(opts.className || "").split(/\s+/).filter(Boolean));
  const attrs = new Map();
  if (opts.attrs) {
    for (const [k, v] of Object.entries(opts.attrs)) attrs.set(k, String(v));
  }
  const elHub = createEventHub();
  let rawHTML = "";
  const el = {
    tagName: String(tag || "div").toUpperCase(),
    id: opts.id || "",
    dataset: Object.assign({}, opts.dataset || {}),
    style: {},
    textContent: "",
    hidden: Boolean(opts.hidden),
    disabled: Boolean(opts.disabled),
    isContentEditable: false,
    parentNode: null,
    get parentElement() { return this.parentNode; },
    children: [],
    offsetWidth: opts.offsetWidth || 180,
    offsetHeight: opts.offsetHeight || 112,
    clientWidth: opts.clientWidth || 800,
    clientHeight: opts.clientHeight || 600,
    focused: false,
    get isConnected() {
      let cur = this;
      while (cur) {
        if (cur === docElement || cur === bodyEl) return true;
        cur = cur.parentNode;
      }
      return false;
    },
    get innerHTML() { return rawHTML; },
    set innerHTML(html) {
      rawHTML = String(html || "");
      for (const c of [...this.children]) {
        c.parentNode = null;
      }
      this.children = [];
      const btnRe = /<button\b([^>]*)>([\s\S]*?)<\/button>/gi;
      let m;
      while ((m = btnRe.exec(rawHTML)) !== null) {
        const attrText = m[1] || "";
        const clsMatch = attrText.match(/\bclass="([^"]*)"/i);
        const actionMatch = attrText.match(/\bdata-action="([^"]*)"/i);
        const botIdMatch = attrText.match(/\bdata-bot-id="([^"]*)"/i);
        const taskIdMatch = attrText.match(/\bdata-task-id="([^"]*)"/i);
        const isDisabled = /\bdisabled\b/i.test(attrText);
        const btn = makeEl("button", {
          className: clsMatch ? clsMatch[1] : "",
          disabled: isDisabled,
          dataset: Object.assign(
            {},
            actionMatch ? { action: actionMatch[1] } : {},
            botIdMatch ? { botId: botIdMatch[1] } : {},
            taskIdMatch ? { taskId: taskIdMatch[1] } : {}
          ),
        });
        this.appendChild(btn);
      }
    },
    classList: {
      add(...cs) { cs.forEach((c) => c && classes.add(c)); },
      remove(...cs) { cs.forEach((c) => classes.delete(c)); },
      contains(c) { return classes.has(c); },
      toggle(c, force) {
        const on = force === undefined ? !classes.has(c) : Boolean(force);
        if (on) classes.add(c); else classes.delete(c);
        return on;
      },
    },
    get className() { return [...classes].join(" "); },
    set className(v) {
      classes.clear();
      String(v || "").split(/\s+/).filter(Boolean).forEach((c) => classes.add(c));
    },
    setAttribute(k, v) { attrs.set(k, String(v)); },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    appendChild(child) {
      if (child.parentNode) child.parentNode.removeChild(child);
      child.parentNode = this;
      this.children.push(child);
      return child;
    },
    removeChild(child) {
      const idx = this.children.indexOf(child);
      if (idx >= 0) this.children.splice(idx, 1);
      child.parentNode = null;
      return child;
    },
    remove() {
      if (this.parentNode) this.parentNode.removeChild(this);
    },
    contains(target) {
      let cur = target;
      while (cur) {
        if (cur === this) return true;
        cur = cur.parentNode;
      }
      return false;
    },
    matchesSingle(s) {
      if (!s) return false;
      if (s === ".context-menu-item:not(:disabled)") {
        return classes.has("context-menu-item") && !this.disabled;
      }
      if (s === ".ws-tree-row[data-path]") {
        return classes.has("ws-tree-row") && Boolean(this.dataset.path);
      }
      if (s.startsWith("#")) return this.id === s.slice(1);
      if (s.startsWith(".") && !s.includes("[") && !s.includes(":") && !s.includes(" ")) {
        return classes.has(s.slice(1));
      }
      return false;
    },
    matchesSelector(sel) {
      return String(sel || "")
        .split(",")
        .map((p) => p.trim())
        .some((p) => this.matchesSingle(p));
    },
    closest(sel) {
      let cur = this;
      while (cur) {
        if (typeof cur.matchesSelector === "function" && cur.matchesSelector(sel)) return cur;
        cur = cur.parentNode;
      }
      return null;
    },
    querySelectorAll(sel) {
      const out = [];
      const walk = (node) => {
        for (const c of node.children || []) {
          if (typeof c.matchesSelector === "function" && c.matchesSelector(sel)) out.push(c);
          walk(c);
        }
      };
      walk(this);
      return out;
    },
    querySelector(sel) {
      return this.querySelectorAll(sel)[0] || null;
    },
    getBoundingClientRect() {
      return opts.rect || { left: 24, top: 80, right: 52, bottom: 108, width: 28, height: 28 };
    },
    focus() {
      this.focused = true;
      docObj.activeElement = this;
    },
    blur() {
      this.focused = false;
      if (docObj.activeElement === this) docObj.activeElement = bodyEl;
    },
    addEventListener(t, fn, o) { elHub.addEventListener(t, fn, o); },
    removeEventListener(t, fn, o) { elHub.removeEventListener(t, fn, o); },
    dispatchEvent(ev) { return elHub.dispatch(ev.type, ev); },
  };
  return el;
}

docElement = makeEl("html", { clientWidth: 1280, clientHeight: 800 });
bodyEl = makeEl("body");
docElement.appendChild(bodyEl);

const appEl = makeEl("div", { id: "app", className: "app" });
bodyEl.appendChild(appEl);

// Sidebar hierarchy: #sidebar > #sidebar-pods-slot > .bot-row > button[data-action="bot-menu"]
const sidebarEl = makeEl("aside", { id: "sidebar", className: "sidebar" });
const sidebarPodsSlot = makeEl("div", { id: "sidebar-pods-slot", className: "sidebar-pods-slot" });
const botRowEl = makeEl("div", { className: "bot-row" });
const sidebarTrigger = makeEl("button", {
  className: "icon-btn bot-row-ellipsis",
  dataset: { action: "bot-menu", botId: "bot-1" },
});
botRowEl.appendChild(sidebarTrigger);
sidebarPodsSlot.appendChild(botRowEl);
sidebarEl.appendChild(sidebarPodsSlot);
appEl.appendChild(sidebarEl);

// Main chat hierarchy: #main > section.chat-tile > (.chat-tile-head + .thread > .thread-scroll > .chat-timeline > .turn-live-thought)
const mainEl = makeEl("main", { id: "main", className: "main" });
const chatTileEl = makeEl("section", { className: "chat-tile", dataset: { tileId: "tile-1" } });
const chatTileHeadEl = makeEl("div", { className: "chat-tile-head" });
const tileMenuTrigger = makeEl("button", {
  className: "icon-btn chat-tile-menu",
  dataset: { action: "bot-menu", botId: "bot-1" },
});
chatTileHeadEl.appendChild(tileMenuTrigger);
const threadEl = makeEl("div", { className: "thread" });
const threadScrollEl = makeEl("div", { className: "thread-scroll" });
const chatTimelineEl = makeEl("div", { className: "chat-timeline" });
const liveThoughtEl = makeEl("div", { className: "turn-live-thought stream-thought-live" });
const streamReasoningEl = makeEl("div", { className: "stream-reasoning" });
chatTimelineEl.appendChild(liveThoughtEl);
chatTimelineEl.appendChild(streamReasoningEl);
threadScrollEl.appendChild(chatTimelineEl);
threadEl.appendChild(threadScrollEl);
chatTileEl.appendChild(chatTileHeadEl);
chatTileEl.appendChild(threadEl);
mainEl.appendChild(chatTileEl);
appEl.appendChild(mainEl);

// Workspace file browser hierarchy: #workspace-pane > #ws-files-host > (.ws-tree-rail > .ws-tree-scroll > .ws-tree-row) + (.ws-viewer-col > .ws-viewer-scroll)
const wsPaneEl = makeEl("aside", { id: "workspace-pane", className: "workspace-pane" });
const wsFilesHostEl = makeEl("div", { id: "ws-files-host", className: "ws-files-host" });
const wsTreeRailEl = makeEl("div", { className: "ws-tree-rail ws-tree-col" });
let wsTreeScrollEl = makeEl("div", { className: "ws-tree-scroll" });
const rowNotes = makeEl("button", {
  className: "ws-tree-row",
  dataset: { path: "/workspace/notes.md", kind: "file" },
});
wsTreeScrollEl.appendChild(rowNotes);
wsTreeRailEl.appendChild(wsTreeScrollEl);
const wsViewerColEl = makeEl("div", { className: "ws-viewer-col" });
const wsViewerScrollEl = makeEl("div", { className: "ws-viewer-scroll" });
wsViewerColEl.appendChild(wsViewerScrollEl);
wsFilesHostEl.appendChild(wsTreeRailEl);
wsFilesHostEl.appendChild(wsViewerColEl);
wsPaneEl.appendChild(wsFilesHostEl);
appEl.appendChild(wsPaneEl);

const docObj = {
  documentElement: docElement,
  body: bodyEl,
  activeElement: bodyEl,
  createElement: (tag) => makeEl(tag),
  addEventListener: (t, fn, o) => docHub.addEventListener(t, fn, o),
  removeEventListener: (t, fn, o) => docHub.removeEventListener(t, fn, o),
};

const winObj = {
  innerWidth: 1280,
  innerHeight: 800,
  addEventListener: (t, fn, o) => winHub.addEventListener(t, fn, o),
  removeEventListener: (t, fn, o) => winHub.removeEventListener(t, fn, o),
};

const task1 = { id: "task-1", pod_id: "pod-1", kind: "task", parent_bot_id: "bot-1", task_seq: 1, task_title: "Fix CI", task_status: "open" };
const bot1 = { id: "bot-1", pod_id: "pod-1", name: "coder", display_name: "Coder", archived: false, tasks: [task1] };
const pod1 = { id: "pod-1", slug: "alpha", role: "owner", encrypted: false, locked: false, bots: [bot1] };

const sandbox = {
  console,
  setTimeout,
  clearTimeout,
  document: docObj,
  window: winObj,
  state: {
    me: { id: "u1", role: "admin" },
    pods: [pod1],
    workspaceByPod: new Map(),
    filesViews: new Map(),
    selectedBotId: "bot-1",
  },
  findBot: (id) => (id === "bot-1" ? bot1 : id === "task-1" ? task1 : null),
  findParentBot: (id) => (id === "task-1" ? bot1 : null),
  isTaskBot: (b) => Boolean(b && b.kind === "task"),
  isPodLocked: (p) => Boolean(p && p.locked),
  selectedPod: () => pod1,
  isModalOpen: () => false,
  isWorkspaceFilesVisible: () => true,
  workspaceFilesHost: () => wsFilesHostEl,
  renderWorkspaceTreeIfVisible: () => {},
  storageGet: () => null,
  storageSet: () => {},
  openModal: () => {},
  closeModal: () => {},
  toast: () => {},
  api: async () => ({}),
};

vm.createContext(sandbox);
for (const key of [
  "ESC_SECTION",
  "ROLE_SECTION",
  "CTX_MENU_SECTION",
  "BOT_MENU_SECTION",
  "WS_CONSTS_SECTION",
  "WS_STATE_SECTION",
  "DRAG_PREDS_SECTION",
  "WS_OPS_SECTION",
]) {
  vm.runInContext(process.env[key], sandbox);
}

const getOpenMainMenu = () =>
  bodyEl.children.find((c) => c.classList && c.classList.contains("context-menu")) || null;
const getOpenWsMenu = () =>
  bodyEl.children.find((c) => c.classList && c.classList.contains("ws-context-menu")) || null;

// =============================================================================
// Part 1: Main portal context menu (openContextMenu / openBotMenu)
// =============================================================================
sidebarTrigger.focus();
sandbox.openBotMenu(sidebarTrigger);
let mainMenu = getOpenMainMenu();
assert.ok(mainMenu, "sidebar bot menu should open");
assert.equal(sidebarTrigger.classList.contains("is-open"), true);
assert.equal(sidebarTrigger.getAttribute("aria-expanded"), "true");

// 1a. Unrelated streaming/thinking scroll containers MUST NOT dismiss openContextMenu.
for (const unrelated of [chatTimelineEl, threadScrollEl, liveThoughtEl, streamReasoningEl, wsTreeScrollEl, wsViewerScrollEl]) {
  docHub.dispatch("scroll", { target: unrelated });
  assert.equal(getOpenMainMenu(), mainMenu, "unrelated scroll on " + unrelated.className + " must NOT dismiss openContextMenu");
}

// 1b. Scrolling inside the menu itself MUST NOT dismiss openContextMenu.
docHub.dispatch("scroll", { target: mainMenu });
assert.equal(getOpenMainMenu(), mainMenu, "scrolling menu root must NOT dismiss openContextMenu");
const firstMainMenuItem = mainMenu.querySelector(".context-menu-item:not(:disabled)");
assert.ok(firstMainMenuItem, "menu item exists");
docHub.dispatch("scroll", { target: firstMainMenuItem });
assert.equal(getOpenMainMenu(), mainMenu, "scrolling inside menu child must NOT dismiss openContextMenu");

// 1c. Simulate renderSidebar() detaching trigger while menu is open:
//     unrelated chat/thought scrolls still keep it open, while scrolling #sidebar-pods-slot or #sidebar dismisses it!
sidebarTrigger.remove();
assert.equal(sidebarTrigger.isConnected, false, "sidebarTrigger detached by simulated renderSidebar()");
const replacementRow = makeEl("div", { className: "bot-row" });
const sidebarTrigger2 = makeEl("button", {
  className: "icon-btn bot-row-ellipsis",
  dataset: { action: "bot-menu", botId: "bot-1" },
});
replacementRow.appendChild(sidebarTrigger2);
sidebarPodsSlot.appendChild(replacementRow);

docHub.dispatch("scroll", { target: chatTimelineEl });
docHub.dispatch("scroll", { target: liveThoughtEl });
assert.equal(getOpenMainMenu(), mainMenu, "chat/thought auto-scroll after renderSidebar() detached trigger must NOT dismiss menu");

// Scrolling #sidebar after trigger detachment MUST dismiss the menu!
docHub.dispatch("scroll", { target: sidebarEl });
assert.equal(getOpenMainMenu(), null, "scrolling #sidebar must dismiss sidebar bot menu even after trigger was detached");
assert.equal(docHub.listenerCount("scroll", true), 0, "scroll listener cleaned up on close");

// Also verify scrolling #sidebar-pods-slot (and full #sidebar replacement) dismisses, and re-clicking replacement trigger toggles closed:
sandbox.openBotMenu(sidebarTrigger2);
mainMenu = getOpenMainMenu();
assert.ok(mainMenu, "re-opened sidebar bot menu");
sidebarTrigger2.remove();
const sidebarTrigger3 = makeEl("button", {
  className: "icon-btn bot-row-ellipsis",
  dataset: { action: "bot-menu", botId: "bot-1" },
});
sidebarPodsSlot.appendChild(sidebarTrigger3);
docHub.dispatch("scroll", { target: sidebarPodsSlot });
assert.equal(getOpenMainMenu(), null, "scrolling #sidebar-pods-slot after trigger detachment must dismiss menu");

// Toggle closed via replacement trigger after renderSidebar():
sandbox.openBotMenu(sidebarTrigger3);
assert.ok(getOpenMainMenu(), "opened on sidebarTrigger3");
sidebarTrigger3.remove();
const sidebarTrigger4 = makeEl("button", {
  className: "icon-btn bot-row-ellipsis",
  dataset: { action: "bot-menu", botId: "bot-1" },
});
sidebarPodsSlot.appendChild(sidebarTrigger4);
sandbox.openBotMenu(sidebarTrigger4);
assert.equal(getOpenMainMenu(), null, "clicking re-rendered trigger for same sidebar bot must toggle menu closed");

// 1d. Multi-tile .chat-tile-head menu stays open when sibling .thread-scroll / .chat-timeline / .turn-live-thought scrolls,
//     even after updateTileHeadEl() detaches the tile menu button!
sandbox.openBotMenu(tileMenuTrigger);
mainMenu = getOpenMainMenu();
assert.ok(mainMenu, "tile head bot menu opened");
tileMenuTrigger.remove(); // simulate updateTileHeadEl()
docHub.dispatch("scroll", { target: threadScrollEl });
docHub.dispatch("scroll", { target: chatTimelineEl });
docHub.dispatch("scroll", { target: liveThoughtEl });
assert.equal(getOpenMainMenu(), mainMenu, "tile thread/thought auto-scroll must NOT dismiss sibling .chat-tile-head menu");
docHub.dispatch("scroll", { target: mainEl });
assert.equal(getOpenMainMenu(), null, "scrolling ancestor #main of .chat-tile-head must dismiss tile menu");

// 1e. window "resize", Escape keydown, and document-level scroll still dismiss openContextMenu cleanly.
sandbox.openBotMenu(sidebarTrigger4);
assert.ok(getOpenMainMenu(), "opened before window resize");
winHub.dispatch("resize", { type: "resize", target: winObj });
assert.equal(getOpenMainMenu(), null, "window resize must dismiss openContextMenu");

sandbox.openBotMenu(sidebarTrigger4);
assert.ok(getOpenMainMenu(), "opened before Escape");
const escEv = docHub.dispatch("keydown", { key: "Escape" });
assert.equal(escEv.defaultPrevented, true, "Escape keydown should preventDefault");
assert.equal(getOpenMainMenu(), null, "Escape must dismiss openContextMenu");

sandbox.openBotMenu(sidebarTrigger4);
assert.ok(getOpenMainMenu(), "opened before document scroll");
docHub.dispatch("scroll", { target: docObj });
assert.equal(getOpenMainMenu(), null, "document-level scroll must dismiss openContextMenu");

// =============================================================================
// Part 2: File browser right-click context menu (handleWorkspaceTreeContextMenu)
// =============================================================================
const ws = sandbox.getWsState(pod1.id);
ws.hydratedTree = true;
ws.selectedPaths = new Set(["/workspace/notes.md"]);

const openWsMenu = (targetRow) => {
  const ok = sandbox.handleWorkspaceTreeContextMenu({
    target: targetRow,
    clientX: 140,
    clientY: 180,
    preventDefault() {},
    stopPropagation() {},
  });
  assert.equal(ok, true, "handleWorkspaceTreeContextMenu should open menu");
  const m = getOpenWsMenu();
  assert.ok(m, ".ws-context-menu mounted on body");
  return m;
};

let wsMenu = openWsMenu(rowNotes);

// 2a. Unrelated scroll containers (.chat-timeline, .turn-live-thought, .thread-scroll, #sidebar, sibling .ws-viewer-scroll)
//     MUST NOT dismiss the file browser right-click menu.
for (const unrelated of [chatTimelineEl, liveThoughtEl, threadScrollEl, streamReasoningEl, sidebarEl, sidebarPodsSlot, wsViewerScrollEl]) {
  docHub.dispatch("scroll", { target: unrelated });
  assert.equal(getOpenWsMenu(), wsMenu, "unrelated scroll on " + (unrelated.id || unrelated.className) + " must NOT dismiss ws-context-menu");
}

// 2b. Scrolling inside .ws-context-menu itself MUST NOT dismiss it.
docHub.dispatch("scroll", { target: wsMenu });
assert.equal(getOpenWsMenu(), wsMenu, "scrolling .ws-context-menu root must NOT dismiss it");
const wsMenuItem = wsMenu.querySelector(".ws-context-menu-item");
assert.ok(wsMenuItem, ".ws-context-menu-item exists");
docHub.dispatch("scroll", { target: wsMenuItem });
assert.equal(getOpenWsMenu(), wsMenu, "scrolling child inside .ws-context-menu must NOT dismiss it");

// 2c. Scrolling .ws-tree-scroll MUST dismiss the file browser context menu.
docHub.dispatch("scroll", { target: wsTreeScrollEl });
assert.equal(getOpenWsMenu(), null, "scrolling .ws-tree-scroll must dismiss ws-context-menu");
assert.equal(docHub.listenerCount("scroll", true), 0, "ws scroll listener removed on close");

// Also verify after tree re-render detaches rowNotes (and even replaces .ws-tree-scroll inside #ws-files-host):
wsMenu = openWsMenu(rowNotes);
rowNotes.remove();
wsTreeScrollEl.remove();
const rebuiltTreeScrollEl = makeEl("div", { className: "ws-tree-scroll" });
const rowNotes2 = makeEl("button", {
  className: "ws-tree-row",
  dataset: { path: "/workspace/notes.md", kind: "file" },
});
rebuiltTreeScrollEl.appendChild(rowNotes2);
wsTreeRailEl.appendChild(rebuiltTreeScrollEl);
wsTreeScrollEl = rebuiltTreeScrollEl;

docHub.dispatch("scroll", { target: chatTimelineEl });
docHub.dispatch("scroll", { target: liveThoughtEl });
assert.equal(getOpenWsMenu(), wsMenu, "chat/thought scroll after tree rebuild must NOT dismiss ws-context-menu");
docHub.dispatch("scroll", { target: wsTreeScrollEl });
assert.equal(getOpenWsMenu(), null, "scrolling rebuilt .ws-tree-scroll must dismiss ws-context-menu");

// Scrolling ancestor #ws-files-host also dismisses:
wsMenu = openWsMenu(rowNotes2);
docHub.dispatch("scroll", { target: wsFilesHostEl });
assert.equal(getOpenWsMenu(), null, "scrolling #ws-files-host must dismiss ws-context-menu");

// 2d. window "resize", Escape keydown, and outside pointerdown still dismiss ws-context-menu cleanly.
wsMenu = openWsMenu(rowNotes2);
winHub.dispatch("resize", { type: "resize", target: winObj });
assert.equal(getOpenWsMenu(), null, "window resize must dismiss ws-context-menu");

wsMenu = openWsMenu(rowNotes2);
const handledEsc = sandbox.handleWorkspaceTreeKeydown({
  key: "Escape",
  target: rowNotes2,
  preventDefault() {},
  stopPropagation() {},
});
assert.equal(handledEsc, true, "Escape handled by handleWorkspaceTreeKeydown");
assert.equal(getOpenWsMenu(), null, "Escape must dismiss ws-context-menu");

wsMenu = openWsMenu(rowNotes2);
const insideItem = wsMenu.querySelector(".ws-context-menu-item");
docHub.dispatch("pointerdown", { target: insideItem });
assert.equal(getOpenWsMenu(), wsMenu, "pointerdown inside .ws-context-menu must NOT prematurely dismiss it");
docHub.dispatch("pointerdown", { target: chatTimelineEl });
assert.equal(getOpenWsMenu(), null, "outside pointerdown must dismiss ws-context-menu");

// =============================================================================
// Part 3: Right-click (contextmenu) on sidebar .task-row / .bot-row opens the
// row's ⋯ menu at the pointer (handleSidebarRowContextMenu).
// =============================================================================
const taskRowEl = makeEl("div", { className: "task-row", dataset: { action: "select-bot", botId: "task-1" } });
const taskTitleEl = makeEl("span", { className: "task-title" });
const taskEllipsis = makeEl("button", {
  className: "icon-btn task-row-ellipsis",
  dataset: { action: "task-menu", taskId: "task-1" },
  attrs: { "aria-expanded": "false" },
});
taskRowEl.appendChild(taskTitleEl);
taskRowEl.appendChild(taskEllipsis);
sidebarPodsSlot.appendChild(taskRowEl);

const botRowEl2 = makeEl("div", { className: "bot-row", dataset: { action: "select-bot", botId: "bot-1" } });
const botNameEl = makeEl("span", { className: "bot-name" });
const botEllipsis = makeEl("button", {
  className: "icon-btn bot-row-ellipsis",
  dataset: { action: "bot-menu", botId: "bot-1" },
});
botRowEl2.appendChild(botNameEl);
botRowEl2.appendChild(botEllipsis);
sidebarPodsSlot.appendChild(botRowEl2);

const rightClick = (target, x, y) => {
  const ev = {
    type: "contextmenu",
    target,
    clientX: x,
    clientY: y,
    defaultPrevented: false,
    propagationStopped: false,
    preventDefault() { this.defaultPrevented = true; },
    stopPropagation() { this.propagationStopped = true; },
  };
  ev.handled = sandbox.handleSidebarRowContextMenu(ev);
  return ev;
};

// 3a. Right-click on a task row's title opens the task menu at the pointer.
sandbox.state.selectedBotId = "bot-1";
let rc = rightClick(taskTitleEl, 300, 200);
assert.equal(rc.handled, true, "right-click on .task-row must be handled");
assert.equal(rc.defaultPrevented, true, "right-click on .task-row must suppress the native context menu");
mainMenu = getOpenMainMenu();
assert.ok(mainMenu, "task context menu opened by right-click");
assert.equal(mainMenu.style.left, "300px");
assert.equal(mainMenu.style.top, "200px");
assert.ok(mainMenu.innerHTML.includes('data-action="task-edit"'), "task menu must offer Edit");
assert.ok(mainMenu.innerHTML.includes("Edit"), "task menu Edit label");
assert.equal(mainMenu.innerHTML.includes("task-rename"), false, "task menu must no longer offer Rename");
assert.equal(taskEllipsis.classList.contains("is-open"), true, "row ⋯ button shows open state");
assert.equal(taskEllipsis.getAttribute("aria-expanded"), "true");
assert.equal(sandbox.state.selectedBotId, "bot-1", "right-click must not select the row");

// 3b. Right-click again on the same row re-opens at the new point (never toggles closed).
rc = rightClick(taskRowEl, 320, 240);
mainMenu = getOpenMainMenu();
assert.ok(mainMenu, "second right-click keeps the menu open");
assert.equal(mainMenu.style.left, "320px");
assert.equal(mainMenu.style.top, "240px");
assert.equal(bodyEl.children.filter((c) => c.classList.contains("context-menu")).length, 1, "only one context menu mounted");

// 3c. Scroll isolation still applies to pointer-anchored menus.
docHub.dispatch("scroll", { target: chatTimelineEl });
docHub.dispatch("scroll", { target: liveThoughtEl });
assert.equal(getOpenMainMenu(), mainMenu, "unrelated chat scroll must NOT dismiss right-click menu");
docHub.dispatch("scroll", { target: sidebarPodsSlot });
assert.equal(getOpenMainMenu(), null, "scrolling the sidebar must dismiss right-click menu");
assert.equal(taskEllipsis.classList.contains("is-open"), false);
assert.equal(taskEllipsis.getAttribute("aria-expanded"), "false");

// 3d. Viewport clamping near the bottom-right corner (menu 180x112, viewport 1280x800, pad 8).
rc = rightClick(taskTitleEl, 1270, 790);
mainMenu = getOpenMainMenu();
assert.equal(mainMenu.style.left, (1280 - 180 - 8) + "px", "x clamped to viewport");
assert.equal(mainMenu.style.top, (800 - 112 - 8) + "px", "y clamped to viewport");
// Negative / off-screen points clamp to the padding.
rc = rightClick(taskTitleEl, -50, -20);
mainMenu = getOpenMainMenu();
assert.equal(mainMenu.style.left, "8px");
assert.equal(mainMenu.style.top, "8px");

// 3e. Right-click elsewhere (not on a row) closes the menu and leaves the native menu alone.
rc = rightClick(chatTimelineEl, 10, 10);
assert.equal(rc.handled, false);
assert.equal(rc.defaultPrevented, false, "non-row right-click keeps the native menu");
assert.equal(getOpenMainMenu(), null, "non-row right-click dismisses the open context menu");

// 3f. Right-click on a bot row opens the bot menu (with New Task) at the pointer.
rc = rightClick(botNameEl, 150, 260);
assert.equal(rc.handled, true);
assert.equal(rc.defaultPrevented, true);
mainMenu = getOpenMainMenu();
assert.ok(mainMenu, "bot context menu opened by right-click");
assert.ok(mainMenu.innerHTML.includes('data-action="new-task"'), "bot menu must offer New Task");
assert.equal(mainMenu.style.left, "150px");
assert.equal(mainMenu.style.top, "260px");
assert.equal(botEllipsis.classList.contains("is-open"), true);
const escEv2 = docHub.dispatch("keydown", { key: "Escape" });
assert.equal(escEv2.defaultPrevented, true);
assert.equal(getOpenMainMenu(), null, "Escape dismisses the right-click bot menu");
assert.equal(botEllipsis.getAttribute("aria-expanded"), "false");

// 3g. Left-clicking ⋯ still anchors below the button and toggles closed on a second click.
sandbox.openTaskMenu(taskEllipsis);
mainMenu = getOpenMainMenu();
assert.ok(mainMenu, "⋯ left-click opens task menu");
assert.equal(mainMenu.style.left, "24px", "⋯ menu anchored to trigger rect left");
assert.equal(mainMenu.style.top, "112px", "⋯ menu anchored below trigger rect bottom + 4");
sandbox.openTaskMenu(taskEllipsis);
assert.equal(getOpenMainMenu(), null, "second ⋯ click toggles the menu closed");

// 3h. Invalid points fall back to trigger anchoring.
sandbox.openBotMenu(botEllipsis, { x: NaN, y: 5 });
mainMenu = getOpenMainMenu();
assert.equal(mainMenu.style.left, "24px");
assert.equal(mainMenu.style.top, "112px");
sandbox.openBotMenu(botEllipsis);
assert.equal(getOpenMainMenu(), null);

// 3i. A row without a ⋯ trigger is ignored (native menu kept).
const bareRow = makeEl("div", { className: "bot-row" });
sidebarPodsSlot.appendChild(bareRow);
rc = rightClick(bareRow, 10, 10);
assert.equal(rc.handled, false);
assert.equal(rc.defaultPrevented, false);
assert.equal(getOpenMainMenu(), null);
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(
		os.Environ(),
		"ESC_SECTION="+escSection,
		"ROLE_SECTION="+roleSection,
		"CTX_MENU_SECTION="+ctxMenuSection,
		"BOT_MENU_SECTION="+botMenuSection,
		"WS_CONSTS_SECTION="+wsConstsSection,
		"WS_STATE_SECTION="+wsStateSection,
		"DRAG_PREDS_SECTION="+dragPredsSection,
		"WS_OPS_SECTION="+wsOpsSection,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("TestContextMenuAndWorkspaceContextMenuScrollIsolationVM failed: %v\n%s", err, string(out))
	}
}

// TestTaskCreateEditAndBotUpdatedVM covers backlog #58's task UI: 1-click blank
// task creation from the bot menu and bare `/task`, `/task <text>` sending only
// the first prompt, the task Edit modal saving only changed name/description
// fields, and handleBotUpdated propagating task metadata + manual flags.
func TestTaskCreateEditAndBotUpdatedVM(t *testing.T) {
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for task create/edit VM test")
	}

	h := Handler()
	req := httptest.NewRequest(http.MethodGet, "/app.js", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js: status = %d", rec.Code)
	}
	appJS := rec.Body.String()

	sliceSection := func(startMarker, endMarker string) string {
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

	for _, dead := range []string{"openNewTaskModal", "saveNewTask", "openRenameTaskModal", "saveRenameTask", "task-create-form", "task-rename"} {
		if strings.Contains(appJS, dead) {
			t.Fatalf("app.js still contains dead task modal code %q", dead)
		}
	}

	taskRowSection := sliceSection("function renderTaskRow(task)", "function closedTasksKey(botId)")
	if !strings.Contains(taskRowSection, "const desc = String(task.task_description || \"\").trim();") ||
		!strings.Contains(taskRowSection, "${desc ? `title=\"${escAttr(desc)}\"` : \"\"}") {
		t.Fatalf("renderTaskRow must expose task_description as the .task-row title tooltip")
	}
	if !strings.Contains(appJS, `document.addEventListener("contextmenu", (e) => {
  handleSidebarRowContextMenu(e);
});`) {
		t.Fatalf("app.js must wire the sidebar row contextmenu listener")
	}

	createSection := sliceSection("async function createTaskForBot(botId, payload = {})", "async function closeTaskById(taskId, opts = {})")
	updateSection := sliceSection("async function updateTaskById(taskId, fields)", "async function deleteTaskById(taskId)")
	editSection := sliceSection("function openEditTaskModal(task)", "function taskCloseAction(taskId)")
	slashSection := sliceSection("async function runTaskCommand(args, ctx)", "async function runInterviewCommand(args, ctx)")
	botUpdatedSection := sliceSection("function handleBotUpdated(ev)", "function handleBotDeleted(ev)")
	taskTitleSection := sliceSection("function taskTitle(t)", "// Human label for any bot or task")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

const task1 = { id: "task-1", pod_id: "pod-1", kind: "task", parent_bot_id: "bot-1", task_seq: 1, task_title: "Fix CI", task_description: "Flaky test", task_status: "open" };
const bot1 = { id: "bot-1", pod_id: "pod-1", name: "coder", display_name: "Coder", archived: false, tasks: [task1] };
const archivedBot = { id: "bot-2", pod_id: "pod-1", name: "old", archived: true, tasks: [] };
const pod1 = { id: "pod-1", bots: [bot1, archivedBot] };
const allBots = () => [bot1, archivedBot, ...bot1.tasks];

let apiCalls = [];
let apiImpl = async (url, opts) => ({});
let toasts = [];
let selected = [];
let focused = [];
let renders = { sidebar: 0, header: 0 };
let modal = null;
let modalClosed = 0;
let upserts = [];
const pendingTimers = [];

const composerInputs = new Map();
const composerFor = (botId) => {
  if (!composerInputs.has(botId)) {
    composerInputs.set(botId, { botId, value: "", focus() { focused.push(botId); } });
  }
  return composerInputs.get(botId);
};

class FakeFormData {
  constructor(form) { this.form = form; }
  get(k) { return Object.prototype.hasOwnProperty.call(this.form._values, k) ? this.form._values[k] : null; }
}

const sandbox = {
  console,
  setTimeout: (fn) => { pendingTimers.push(fn); return pendingTimers.length; },
  clearTimeout: () => {},
  FormData: FakeFormData,
  state: {
    pods: [pod1],
    selectedBotId: "bot-1",
    userMenuOpen: false,
    composerDrafts: new Map(),
  },
  esc: (s) => String(s ?? "").replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;"),
  escAttr: (s) => String(s ?? "").replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;"),
  field: (label, inner, hint) => "<label>" + label + "</label>" + inner + (hint ? "<small>" + hint + "</small>" : ""),
  api: async (url, opts) => { apiCalls.push({ url, opts: JSON.parse(JSON.stringify(opts || {})) }); return apiImpl(url, opts); },
  toast: (msg, kind) => { toasts.push({ msg, kind }); },
  findBot: (id) => allBots().find((b) => b.id === id) || null,
  findParentBot: (id) => { const t = allBots().find((b) => b.id === id); return t && t.parent_bot_id ? allBots().find((b) => b.id === t.parent_bot_id) : null; },
  findPodForBot: () => pod1,
  isTaskBot: (b) => Boolean(b && b.kind === "task"),
  isPodLocked: () => false,
  selectedBot: () => sandbox.findBot(sandbox.state.selectedBotId),
  upsertBotOrTaskInPods: (record) => {
    upserts.push(record);
    if (!bot1.tasks.some((t) => t.id === record.id)) bot1.tasks.push({ ...record });
    return true;
  },
  selectBot: (id) => { selected.push(id); sandbox.state.selectedBotId = id; },
  findComposerInputForBot: (id) => composerFor(id),
  renderSidebar: () => { renders.sidebar++; },
  renderHeader: () => { renders.header++; },
  openModal: (title, html, opts) => { modal = { title, html, opts }; },
  closeModal: () => { modalClosed++; modal = null; },
  findFormSubmitButton: (form) => form._btn,
  getAttachments: () => [],
  persistComposerDrafts: () => {},
  autosize: () => {},
  hideSlashAutocomplete: () => {},
  openUnlockPodModal: () => {},
  submitComposer: () => {},
  findTileElForBot: () => null,
  getVisibleTileLeaves: () => [],
  refreshOpenPodBotsPane: () => {},
  deselectArchivedOrRemovedBot: () => {},
  deselectChildTaskIfParentArchived: () => {},
};
vm.createContext(sandbox);
for (const key of ["TASK_TITLE_SECTION", "CREATE_SECTION", "UPDATE_SECTION", "EDIT_SECTION", "SLASH_SECTION", "BOT_UPDATED_SECTION"]) {
  vm.runInContext(process.env[key], sandbox);
}

const reset = () => {
  apiCalls = [];
  toasts = [];
  selected = [];
  focused = [];
  upserts = [];
  renders = { sidebar: 0, header: 0 };
  modal = null;
  modalClosed = 0;
};

(async () => {
  // ---------------------------------------------------------------------------
  // 1. Bot menu "New Task": no modal, POST {} directly, select + focus composer.
  // ---------------------------------------------------------------------------
  reset();
  let nextTaskSeq = 2;
  apiImpl = async (url, opts) => {
    if (url === "/api/bots/bot-1/tasks") {
      const id = "task-" + nextTaskSeq;
      return { id, kind: "task", parent_bot_id: "bot-1", pod_id: "pod-1", task_seq: nextTaskSeq++, task_title: "", task_description: "" };
    }
    return {};
  };
  let created = await sandbox.newTaskMenuAction("bot-1");
  assert.equal(modal, null, "New Task must not open a modal");
  assert.equal(apiCalls.length, 1);
  assert.equal(apiCalls[0].url, "/api/bots/bot-1/tasks");
  assert.equal(apiCalls[0].opts.method, "POST");
  assert.deepEqual(apiCalls[0].opts.body, {}, "New Task sends an empty body");
  assert.equal(created.id, "task-2");
  assert.deepEqual(selected, ["task-2"], "new task selected");
  assert.deepEqual(focused, ["task-2"], "new task composer focused");
  assert.equal(upserts.length, 1);
  assert.equal(upserts[0].parent_bot_id, "bot-1");

  // Archived bots and tasks are ignored.
  reset();
  assert.equal(await sandbox.newTaskMenuAction("bot-2"), null);
  assert.equal(await sandbox.newTaskMenuAction("task-1"), null);
  assert.equal(await sandbox.newTaskMenuAction("missing"), null);
  assert.equal(apiCalls.length, 0, "no POST for archived bot / task / unknown id");

  // Double-click guard: a second click while the first is in flight is refused.
  reset();
  let releaseCreate;
  apiImpl = (url) => new Promise((res) => { releaseCreate = () => res({ id: "task-9", kind: "task", parent_bot_id: "bot-1", task_seq: 9 }); });
  const p1 = sandbox.newTaskMenuAction("bot-1");
  const p2 = sandbox.newTaskMenuAction("bot-1");
  assert.equal(await p2, null, "second click while in flight returns null");
  assert.equal(apiCalls.length, 1, "double click must POST only once");
  assert.ok(toasts.some((t) => t.kind === "warn" && /already in progress/.test(t.msg)));
  releaseCreate();
  assert.equal((await p1).id, "task-9");
  assert.deepEqual(selected, ["task-9"]);

  // Errors are toasted and release the guard.
  reset();
  apiImpl = async () => { throw new Error("boom"); };
  assert.equal(await sandbox.newTaskMenuAction("bot-1"), null);
  assert.ok(toasts.some((t) => t.kind === "error" && t.msg === "boom"));
  assert.deepEqual(selected, []);
  apiImpl = async () => ({ id: "task-10", kind: "task", parent_bot_id: "bot-1", task_seq: 10 });
  assert.equal((await sandbox.newTaskMenuAction("bot-1")).id, "task-10", "guard released after error");

  // Composer not yet mounted: focus retries on the next tick.
  reset();
  pendingTimers.length = 0;
  const realFind = sandbox.findComposerInputForBot;
  let mounted = false;
  sandbox.findComposerInputForBot = (id) => (mounted ? realFind(id) : null);
  apiImpl = async () => ({ id: "task-11", kind: "task", parent_bot_id: "bot-1", task_seq: 11 });
  await sandbox.newTaskMenuAction("bot-1");
  assert.deepEqual(focused, []);
  assert.equal(pendingTimers.length, 1, "focus retry scheduled");
  mounted = true;
  pendingTimers.shift()();
  assert.deepEqual(focused, ["task-11"], "composer focused after mount");
  sandbox.findComposerInputForBot = realFind;

  // ---------------------------------------------------------------------------
  // 2. Bare "/task" and "/task <text>" from the composer.
  // ---------------------------------------------------------------------------
  const runSlash = async (args, rawText) => {
    const ta = composerFor("bot-1");
    ta.value = rawText;
    sandbox.state.selectedBotId = "bot-1";
    const res = await sandbox.runTaskCommand(args, { bot: bot1, pod: pod1, ta, rawText });
    return { res, ta };
  };

  reset();
  apiImpl = async () => ({ id: "task-12", kind: "task", parent_bot_id: "bot-1", task_seq: 12 });
  let out = await runSlash("", "/task");
  assert.equal(out.res.handled, true);
  assert.equal(out.ta.value, "", "composer cleared");
  assert.equal(modal, null, "bare /task must not open a modal");
  assert.equal(apiCalls.length, 1);
  assert.deepEqual(apiCalls[0].opts.body, {}, "bare /task sends an empty body");
  assert.deepEqual(selected, ["task-12"]);
  assert.deepEqual(focused, ["task-12"]);

  reset();
  apiImpl = async () => ({ id: "task-13", kind: "task", parent_bot_id: "bot-1", task_seq: 13 });
  out = await runSlash("Investigate the CI flake", "/task Investigate the CI flake");
  assert.equal(out.ta.value, "");
  assert.deepEqual(apiCalls[0].opts.body, { prompt: "Investigate the CI flake" }, "/task <text> sends only the prompt");
  assert.equal("title" in apiCalls[0].opts.body, false);
  assert.equal("description" in apiCalls[0].opts.body, false);
  assert.deepEqual(selected, ["task-13"]);
  assert.deepEqual(focused, ["task-13"]);

  // /task from inside a task creates a sibling under the parent bot.
  reset();
  apiImpl = async () => ({ id: "task-14", kind: "task", parent_bot_id: "bot-1", task_seq: 14 });
  const taInTask = composerFor("task-1");
  taInTask.value = "/task";
  await sandbox.runTaskCommand("", { bot: task1, pod: pod1, ta: taInTask, rawText: "/task" });
  assert.equal(apiCalls[0].url, "/api/bots/bot-1/tasks");

  // Failure restores the composer text.
  reset();
  apiImpl = async () => { throw new Error("nope"); };
  out = await runSlash("Do the thing", "/task Do the thing");
  assert.equal(out.ta.value, "/task Do the thing", "composer text restored on failure");
  assert.ok(toasts.some((t) => t.kind === "error" && t.msg === "nope"));

  // ---------------------------------------------------------------------------
  // 3. Edit Task modal: only changed fields are PUT; no-op skips the request.
  // ---------------------------------------------------------------------------
  const openEdit = (task) => {
    sandbox.openEditTaskModal(task);
    assert.ok(modal, "Edit Task modal opened");
    assert.equal(modal.title, "Edit Task");
    assert.ok(modal.html.includes('data-form="task-edit"'));
    assert.ok(modal.html.includes('<input type="text" name="title"'));
    assert.ok(modal.html.includes('<textarea name="description" rows="3"'));
    return {
      dataset: { taskId: task.id },
      _values: { title: task.task_title || "", description: task.task_description || "" },
      _btn: { disabled: false },
    };
  };

  const fresh = () => {
    task1.task_title = "Fix CI";
    task1.task_description = "Flaky test";
    task1.task_title_manual = false;
    task1.task_description_manual = false;
  };

  // Pre-fill + placeholders.
  fresh();
  reset();
  sandbox.openEditTaskModal(task1);
  assert.ok(modal.html.includes('value="Fix CI"'), "name pre-filled");
  assert.ok(modal.html.includes(">Flaky test</textarea>"), "description pre-filled");
  assert.ok(modal.html.includes('placeholder="Task #1 (auto-inferred from first prompt)"'));
  assert.ok(modal.html.includes('placeholder="Short description (auto-inferred from first prompt)"'));
  sandbox.openEditTaskModal(bot1);
  assert.ok(modal.title === "Edit Task" && modal.html.includes('data-task-id="task-1"'), "non-task is ignored");

  // No-op save (whitespace-only differences) closes without a PUT.
  fresh();
  reset();
  let form = openEdit(task1);
  form._values.title = "  Fix CI ";
  await sandbox.saveEditTask(form);
  assert.equal(apiCalls.length, 0, "no-op edit must not PUT");
  assert.equal(modalClosed, 1);

  // Name only.
  fresh();
  reset();
  apiImpl = async () => ({ id: "task-1", task_title: "Fix CI pipeline", task_title_manual: true, task_description: "Flaky test", task_description_manual: false });
  form = openEdit(task1);
  form._values.title = " Fix CI pipeline ";
  await sandbox.saveEditTask(form);
  assert.equal(apiCalls.length, 1);
  assert.equal(apiCalls[0].url, "/api/bots/task-1");
  assert.equal(apiCalls[0].opts.method, "PUT");
  assert.deepEqual(apiCalls[0].opts.body, { task_title: "Fix CI pipeline" });
  assert.equal(task1.task_title, "Fix CI pipeline");
  assert.equal(task1.task_title_manual, true);
  assert.equal(modalClosed, 1);
  assert.ok(renders.sidebar >= 1 && renders.header >= 1, "sidebar + header re-rendered");

  // Description only.
  fresh();
  reset();
  apiImpl = async () => ({ id: "task-1", task_title: "Fix CI", task_description: "Quarantine flaky tests", task_description_manual: true });
  form = openEdit(task1);
  form._values.description = "Quarantine flaky tests";
  await sandbox.saveEditTask(form);
  assert.deepEqual(apiCalls[0].opts.body, { task_description: "Quarantine flaky tests" });
  assert.equal(task1.task_description, "Quarantine flaky tests");
  assert.equal(task1.task_description_manual, true);

  // Both fields.
  fresh();
  reset();
  apiImpl = async () => ({});
  form = openEdit(task1);
  form._values.title = "New name";
  form._values.description = "New desc";
  await sandbox.saveEditTask(form);
  assert.deepEqual(apiCalls[0].opts.body, { task_title: "New name", task_description: "New desc" });
  assert.equal(task1.task_title, "New name", "falls back to sent fields when PUT returns no record");
  assert.equal(task1.task_description, "New desc");

  // Clearing both fields is allowed (empty strings are sent).
  fresh();
  reset();
  apiImpl = async () => ({});
  form = openEdit(task1);
  form._values.title = "   ";
  form._values.description = "";
  await sandbox.saveEditTask(form);
  assert.deepEqual(apiCalls[0].opts.body, { task_title: "", task_description: "" });
  assert.equal(task1.task_title, "");
  assert.equal(task1.task_description, "");
  assert.equal(toasts.some((t) => t.kind === "warn"), false, "empty fields are not rejected");

  // Setting a description on a task that had none, leaving the blank name alone.
  task1.task_title = "";
  task1.task_description = "";
  reset();
  apiImpl = async () => ({});
  form = openEdit(task1);
  form._values.description = "Only a description";
  await sandbox.saveEditTask(form);
  assert.deepEqual(apiCalls[0].opts.body, { task_description: "Only a description" });

  // Failure keeps the modal open and re-enables the submit button.
  fresh();
  reset();
  apiImpl = async () => { throw new Error("denied"); };
  form = openEdit(task1);
  form._values.title = "X";
  await sandbox.saveEditTask(form);
  assert.equal(modalClosed, 0);
  assert.equal(form._btn.disabled, false);
  assert.equal(task1.task_title, "Fix CI", "failed edit leaves state untouched");

  // ---------------------------------------------------------------------------
  // 4. handleBotUpdated propagates task metadata + manual flags.
  // ---------------------------------------------------------------------------
  fresh();
  reset();
  sandbox.handleBotUpdated({
    bot_id: "task-1",
    payload: {
      id: "task-1",
      task_title: "Inferred title",
      task_description: "Inferred description",
      task_title_manual: false,
      task_description_manual: true,
      avatar_config: "should-not-copy",
    },
  });
  assert.equal(task1.task_title, "Inferred title");
  assert.equal(task1.task_description, "Inferred description");
  assert.equal(task1.task_title_manual, false);
  assert.equal(task1.task_description_manual, true);
  assert.equal(task1.avatar_config, undefined, "non-task keys are not copied onto tasks");
  assert.ok(renders.sidebar >= 1);

  // ---------------------------------------------------------------------------
  // 5. Clearing fields with Go omitempty JSON: the PUT response and bot_updated
  //    payload OMIT empty task_title / task_description (and false *_manual).
  // ---------------------------------------------------------------------------
  const setFilled = () => {
    task1.task_title = "Fix CI";
    task1.task_description = "Flaky test";
    task1.task_title_manual = true;
    task1.task_description_manual = true;
  };
  const assertClearedEverywhere = (label) => {
    assert.equal(task1.task_title, "", label + ": local task_title cleared");
    assert.equal(task1.task_description, "", label + ": local task_description cleared");
    // Sidebar row + header label fall back to "Task #<seq>"; the header's
    // .header-bot-desc renders only when task_description is truthy.
    assert.equal(sandbox.taskTitle(task1), "Task #1", label + ": sidebar/header label falls back");
    assert.ok(renders.sidebar >= 1 && renders.header >= 1, label + ": sidebar + header re-rendered");
    modal = null;
    sandbox.openEditTaskModal(task1);
    assert.ok(modal.html.includes('name="title" value=""'), label + ": Edit modal name is empty");
    assert.ok(modal.html.includes('min-height:64px"></textarea>'), label + ": Edit modal description is empty");
    assert.equal(modal.html.includes("Fix CI"), false, label + ": stale name not shown");
    assert.equal(modal.html.includes("Flaky test"), false, label + ": stale description not shown");
  };

  // 5a. PUT returns the full task record with the cleared keys omitted.
  setFilled();
  reset();
  apiImpl = async () => JSON.parse(JSON.stringify({ id: "task-1", kind: "task", parent_bot_id: "bot-1", pod_id: "pod-1", task_seq: 1, task_status: "open", task_title_manual: true }));
  form = openEdit(task1);
  form._values.title = "";
  form._values.description = "";
  await sandbox.saveEditTask(form);
  assert.deepEqual(apiCalls[0].opts.body, { task_title: "", task_description: "" });
  assert.equal(task1.task_title_manual, true, "manual flag from response kept");
  assert.equal(task1.task_description_manual, false, "omitted manual flag maps to false");
  assertClearedEverywhere("PUT omitempty");

  // 5b. A bot_updated SSE full task payload omitting the cleared keys.
  setFilled();
  reset();
  sandbox.handleBotUpdated({
    bot_id: "task-1",
    payload: JSON.parse(JSON.stringify({ id: "task-1", kind: "task", parent_bot_id: "bot-1", pod_id: "pod-1", task_seq: 1, task_status: "open", state: "sleeping" })),
  });
  assert.equal(task1.task_title_manual, false);
  assert.equal(task1.task_description_manual, false);
  assertClearedEverywhere("bot_updated omitempty");

  // 5c. A partial payload without kind "task" never wipes task metadata.
  setFilled();
  reset();
  sandbox.handleBotUpdated({ bot_id: "task-1", payload: { id: "task-1", state: "thinking" } });
  assert.equal(task1.task_title, "Fix CI", "partial payload keeps title");
  assert.equal(task1.task_description, "Flaky test", "partial payload keeps description");
  assert.equal(task1.task_title_manual, true);
  assert.equal(task1.state, "thinking");

  // 5d. PUT returns a record without kind: sent cleared values still apply.
  setFilled();
  reset();
  apiImpl = async () => ({ id: "task-1" });
  form = openEdit(task1);
  form._values.title = "";
  form._values.description = "";
  await sandbox.saveEditTask(form);
  assertClearedEverywhere("PUT partial record");

  // ---------------------------------------------------------------------------
  // 6. Name placeholder without a task_seq never renders "Task # (...)".
  // ---------------------------------------------------------------------------
  reset();
  sandbox.openEditTaskModal({ id: "task-x", kind: "task", parent_bot_id: "bot-1", task_title: "" });
  assert.ok(modal.html.includes('placeholder="Auto-inferred from first prompt"'));
  assert.equal(modal.html.includes("Task # "), false);
})().catch((e) => {
  console.error(e);
  process.exit(1);
});
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(
		os.Environ(),
		"CREATE_SECTION="+createSection,
		"UPDATE_SECTION="+updateSection,
		"EDIT_SECTION="+editSection,
		"SLASH_SECTION="+slashSection,
		"BOT_UPDATED_SECTION="+botUpdatedSection,
		"TASK_TITLE_SECTION="+taskTitleSection,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("TestTaskCreateEditAndBotUpdatedVM failed: %v\n%s", err, string(out))
	}
}

// TestRatchetDispatchChestPlateGeometry guards backlog #60: the "Mini-Bot
// Dispatch" chest plate must span the full chest cavity (hex hub in the upper
// chest, three separated mini-bots below it, conduits from the hub perimeter
// to each antenna cap) for the default frame and every built-in torso preset,
// while the other chest styles keep emitting their centered badges.
func TestRatchetDispatchChestPlateGeometry(t *testing.T) {
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for Ratchet chest plate geometry test")
	}
	h := Handler()
	req := httptest.NewRequest(http.MethodGet, "/ratchet-custom.js", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /ratchet-custom.js: status = %d", rec.Code)
	}
	dir := t.TempDir()
	modPath := dir + "/ratchet-custom.mjs"
	if err := os.WriteFile(modPath, rec.Body.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	script := `
import assert from "node:assert/strict";
const M = await import(process.argv[1]);
const { emitRatchetChestPlate, morphTorso2D, resolveRatchetMorph, normalizeRatchetConfig, RATCHET_TORSO_SHAPES, RATCHET_CHEST_STYLES } = M;

function record(style, chestScale, state) {
  const calls = [];
  const r = {
    line: (color, pts, w, a) => calls.push({ kind: "line", color, pts, w, a }),
    loop: (color, pts, w, a) => calls.push({ kind: "loop", color, pts, w, a }),
    dot: (pt, color, rad, a) => calls.push({ kind: "dot", color, pts: [pt], w: rad, a }),
    beam: (p, q, color, w) => calls.push({ kind: "beam", color, pts: [p, q], w }),
  };
  const palette = { primary: [0, 1, 0], secondary: [0, 0, 1], accent: [1, 0.5, 0], highlight: [1, 1, 0] };
  emitRatchetChestPlate(r, { chestStyle: style, chestIcon: "docker" }, palette, chestScale, state);
  return { calls, palette };
}
const near = (a, b, eps, msg) => assert.ok(Math.abs(a - b) <= eps, msg + ": " + a + " vs " + b);
const xs = (pts) => pts.map((p) => p[0]);
const ys = (pts) => pts.map((p) => p[1]);
const bbox = (pts) => ({ x0: Math.min(...xs(pts)), x1: Math.max(...xs(pts)), y0: Math.min(...ys(pts)), y1: Math.max(...ys(pts)) });
function segDist(p, a, b) {
  const dx = b[0] - a[0], dy = b[1] - a[1];
  const u = Math.max(0, Math.min(1, ((p[0] - a[0]) * dx + (p[1] - a[1]) * dy) / (dx * dx + dy * dy)));
  return Math.hypot(p[0] - a[0] - u * dx, p[1] - a[1] - u * dy);
}
function polyDist(p, poly) {
  let d = Infinity;
  for (let i = 0; i < poly.length; i++) d = Math.min(d, segDist(p, poly[i], poly[(i + 1) % poly.length]));
  return d;
}
// x of a polyline at height y (or y at x when byX), linear between vertices.
function interp(poly, v, byX) {
  const k = byX ? 0 : 1, o = byX ? 1 : 0;
  for (let i = 0; i + 1 < poly.length; i++) {
    const a = poly[i], b = poly[i + 1];
    if ((v - a[k]) * (v - b[k]) <= 0 && a[k] !== b[k]) return a[o] + ((v - a[k]) / (b[k] - a[k])) * (b[o] - a[o]);
  }
  return null;
}

function dispatchParts(tm, chestScale) {
  const { calls, palette } = record("dispatch", chestScale, tm ? { torsoMorph: tm } : {});
  for (const c of calls) for (const p of c.pts) assert.ok(Number.isFinite(p[0]) && Number.isFinite(p[1]), "finite coords");
  const hex = calls[0];
  assert.equal(hex.kind, "loop");
  assert.equal(hex.pts.length, 6);
  const conduits = calls.filter((c) => c.kind === "line" && c.color === palette.accent);
  const octs = calls.filter((c) => c.kind === "loop" && c.pts.length === 8);
  const caps = calls.filter((c) => c.kind === "line" && c.pts.length === 5);
  const ears = calls.filter((c) => c.kind === "line" && c.pts.length === 4 && c.color !== palette.accent);
  assert.equal(conduits.length, 3);
  assert.equal(octs.length, 3);
  assert.equal(caps.length, 3);
  assert.equal(ears.length, 6);
  const heads = octs.map((o, i) => bbox([...o.pts, ...ears[2 * i].pts, ...ears[2 * i + 1].pts]));
  return { calls, hex, conduits, octs, caps, heads };
}

// ---- default frame: exact pre-customization (dc08f85) geometry ----
for (const tm of [undefined, { shoulderWidth: 1, chestScale: 1, torsoDrop: 0 }]) {
  const d = dispatchParts(tm, 1);
  const all = d.calls.filter((c) => c.kind === "line" || c.kind === "loop").flatMap((c) => c.pts);
  const b = bbox(all);
  near(b.x0, 337, 1e-9, "default min x");
  near(b.x1, 949, 1e-9, "default max x");
  assert.ok(b.x1 - b.x0 > 550, "full-chest span");
  for (let i = 0; i < 6; i++) {
    near(d.hex.pts[i][0], 645 + 55 * Math.cos((Math.PI * i) / 3), 1e-9, "hex x");
    near(d.hex.pts[i][1], 757 + 55 * Math.sin((Math.PI * i) / 3), 1e-9, "hex y");
  }
  assert.equal(d.hex.w, 3.4);
  // dc08f85 routing; roots snapped from (598|645|692, 776|805|776) onto the
  // drawn hex edges (<3 px) so the wire never detaches from the hub.
  const orig = [
    [[598, 776], [574, 793], [424, 821], [400, 857]],
    [[645, 805], [645, 857]],
    [[692, 776], [717, 793], [866, 821], [886, 857]],
  ];
  d.conduits.forEach((c, i) => {
    assert.equal(c.pts.length, orig[i].length);
    c.pts.forEach((p, k) => {
      near(p[0], orig[i][k][0], k === 0 ? 3.1 : 1e-9, "conduit " + i + " x" + k);
      near(p[1], orig[i][k][1], k === 0 ? 0.5 : 1e-9, "conduit " + i + " y" + k);
    });
    assert.ok(polyDist(c.pts[0], d.hex.pts) < 1e-9, "conduit " + i + " root on hex");
  });
  assert.deepEqual(d.heads.map((h) => [h.x0, h.x1, h.y0, h.y1]), [
    [337, 463, 887, 966], [580, 706, 887, 966], [823, 949, 887, 966],
  ]);
}

// ---- pulse ring follows the hub ----
{
  const { calls } = record("dispatch", 1, { dispatch: 0.5 });
  const pulse = calls[1];
  assert.equal(pulse.kind, "loop");
  near(pulse.pts[0][0], 645 + 8 + 35 * 0.5, 1e-9, "pulse radius");
  near(pulse.pts[0][1], 757, 1e-9, "pulse center y");
  assert.ok(calls.some((c) => c.kind === "dot" && c.w === 6), "conduit activity dot while dispatching");
}

// ---- every built-in torso preset, with fine shoulderWidth extremes ----
const cavityLeft = [[213, 1027], [213, 950], [292, 769], [574, 706]];
const cavityRight = [[717, 720], [966, 792], [1035, 950], [1035, 1009]];
const cavityBottom = [[295, 1026], [497, 1006], [645, 1002], [802, 1006], [958, 1026]];
let checked = 0, minWall = Infinity, minBottom = Infinity, minGap = Infinity, minHex = Infinity;
for (const shape of RATCHET_TORSO_SHAPES) {
  for (const sw of [0.65, 1, 1.45]) {
    const cfg = normalizeRatchetConfig({ torsoShape: shape.id, ratchetMorph: { shoulderWidth: sw } });
    const tm = resolveRatchetMorph(cfg).torso;
    const label = shape.id + "/sw=" + sw;
    const T = (p) => morphTorso2D(p, tm);
    const d = dispatchParts(tm, tm.chestScale);
    const cs = tm.chestScale;
    const hexB = bbox(d.hex.pts);
    // mini-bots separated horizontally, left to right
    for (let i = 0; i + 1 < 3; i++) {
      minGap = Math.min(minGap, d.heads[i + 1].x0 - d.heads[i].x1);
      assert.ok(d.heads[i].x1 < d.heads[i + 1].x0 - 40, label + ": bots " + i + "/" + (i + 1) + " overlap");
    }
    // whole layout still spans the chest
    assert.ok(d.heads[2].x1 - d.heads[0].x0 > 500, label + ": span " + (d.heads[2].x1 - d.heads[0].x0));
    for (let i = 0; i < 3; i++) {
      const head = d.heads[i];
      const capB = bbox(d.caps[i].pts);
      // hub strictly above the antenna caps and octagons
      minHex = Math.min(minHex, capB.y0 - hexB.y1);
      assert.ok(hexB.y1 < capB.y0 - 30, label + ": hex reaches antenna " + i);
      assert.ok(hexB.y1 < bbox(d.octs[i].pts).y0 - 60, label + ": hex reaches octagon " + i);
      // mini-bots stay inside the morphed chest cavity
      const L = cavityLeft.map(T), Rw = cavityRight.map(T), B = cavityBottom.map(T);
      // (the frame is drawn as straight beams between morphed vertices)
      const botPts = [...d.caps[i].pts, ...d.octs[i].pts, ...d.calls.filter((c) => c.kind === "line" && c.pts.length === 4 && c.color !== d.conduits[0].color).slice(2 * i, 2 * i + 2).flatMap((c) => c.pts)];
      for (const [x, y] of botPts) {
        const lx = interp(L, y, false), rx = interp(Rw, Math.min(y, Rw[3][1]), false);
        minWall = Math.min(minWall, x - lx, rx - x);
        assert.ok(lx != null && x > lx + 15, label + ": bot " + i + " crosses left wall at y=" + y + " (" + x + " vs " + lx + ")");
        assert.ok(rx != null && x < rx - 15, label + ": bot " + i + " crosses right wall at y=" + y + " (" + x + " vs " + rx + ")");
      }
      const BL = [[225, 924], [295, 1026]].map(T), BR = [[1029, 935], [958, 1026]].map(T);
      for (const [x, y] of botPts) {
        const by = interp(B, x, true);
        if (by != null) minBottom = Math.min(minBottom, by - y);
        if (by != null) assert.ok(y < by - 15, label + ": bot " + i + " crosses bottom edge at x=" + x);
        const bl = interp(BL, y, false), br = interp(BR, y, false);
        if (bl != null) assert.ok(x > bl + 15, label + ": bot " + i + " crosses left bevel");
        if (br != null) assert.ok(x < br - 15, label + ": bot " + i + " crosses right bevel");
      }
      // conduit: starts on the hex perimeter, ends on the antenna cap
      const path = d.conduits[i].pts;
      assert.ok(polyDist(path[0], d.hex.pts) < 1e-9, label + ": conduit " + i + " starts off hex (" + polyDist(path[0], d.hex.pts) + ")");
      const end = path[path.length - 1];
      assert.ok(end[1] > capB.y0 && end[1] < capB.y1, label + ": conduit " + i + " misses cap vertically");
      assert.ok(end[0] >= capB.x0 && end[0] <= capB.x1, label + ": conduit " + i + " misses cap horizontally");
      // cap is rigid (uniform cs): stem stays vertical, cap width = 20*cs
      near(capB.x1 - capB.x0, 20 * cs, 1e-9, label + ": cap width");
      near(capB.y1 - capB.y0, 10 * cs, 1e-9, label + ": cap height");
      for (let k = 0; k + 1 < path.length; k++) assert.ok(path[k + 1][1] > path[k][1], label + ": conduit " + i + " not descending");
    }
    checked++;
  }
}
assert.equal(checked, RATCHET_TORSO_SHAPES.length * 3);
console.log("min clearances: wall", minWall.toFixed(1), "bottom", minBottom.toFixed(1), "bot gap", minGap.toFixed(1), "hex-to-cap", minHex.toFixed(1));

// ---- the other chest styles still emit their centered badges ----
for (const s of RATCHET_CHEST_STYLES) {
  if (s.id === "dispatch" || s.id === "svg") continue;
  for (const cs of [1, 0.94, 1.12]) {
    const a = record(s.id, cs, { t: 1.3, openJaw: 0.4 }).calls;
    const b = record(s.id, cs, { t: 1.3, openJaw: 0.4, torsoMorph: { shoulderWidth: 1.4, chestScale: cs, torsoDrop: 24 } }).calls;
    assert.ok(a.length > 0, s.id + " emits beams");
    assert.deepEqual(b, a, s.id + " ignores torsoMorph");
    const pts = a.flatMap((c) => c.pts);
    for (const p of pts) assert.ok(Number.isFinite(p[0]) && Number.isFinite(p[1]), s.id + " finite");
    const bb = bbox(pts);
    near((bb.x0 + bb.x1) / 2, 645, 8, s.id + " centered x");
    assert.ok(bb.x1 - bb.x0 < 108 * cs * 2.4, s.id + " stays a badge");
  }
}
{
  const svg = record("svg", 1, {}).calls;
  assert.ok(svg.length > 0, "svg style draws its bezel");
}
console.log("ok");
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script, "file://"+modPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Ratchet chest plate geometry test failed: %v\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
	t.Log(strings.TrimSpace(string(out)))
}

func TestWorkspaceVideoPreviewIconAndSpacebarPTT(t *testing.T) {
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
	appJS := getAsset("/app.js")
	css := getAsset("/styles.css")
	for _, want := range []string{".ws-video-stage {", ".ws-video-preview {", ".ws-video-fallback {", ".ws-video-caption {"} {
		if !strings.Contains(css, want) {
			t.Errorf("styles.css missing %q", want)
		}
	}

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for workspace video preview VM test")
	}
	sliceSection := func(startMarker, endMarker string) string {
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

	escSection := sliceSection("const ESC_MAP =", "function num(")
	interactiveSection := sliceSection("function isFormOrInteractiveElement(el)", "function formatModalFooterAttrs(attrs)")
	iconSection := sliceSection("const WS_VIDEO_EXT_RE =", "// Workspace tool visibility & singleton tiling")
	bodySection := sliceSection("function workspaceImagePreviewURL(file, ws)", "function renderViewerTargetBadge(ws)")
	viewerSection := sliceSection("// Update only the File Viewer column", "function revealWorkspacePath(host, ws)")
	pauseSection := sliceSection("function pauseHiddenWorkspaceVideos()", "function renderWorkspacePaneIfVisible(podId)")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

let replacedNext = null;
function makeVideo(src, opts = {}) {
  const attrs = new Map([["src", src]]);
  const listeners = {};
  const v = {
    tagName: "VIDEO",
    dataset: { src },
    paused: opts.paused !== undefined ? opts.paused : false,
    error: null,
    isConnected: true,
    videoWidth: 640,
    videoHeight: 360,
    stage: null,
    hiddenAncestor: Boolean(opts.hidden),
    pauseCalls: 0,
    loadCalls: 0,
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    removeAttribute(k) { attrs.delete(k); },
    pause() { this.paused = true; this.pauseCalls++; },
    load() { this.loadCalls++; },
    addEventListener(type, fn) { (listeners[type] = listeners[type] || []).push(fn); },
    fire(type) { for (const fn of listeners[type] || []) fn({ type, target: v }); },
    closest(sel) {
      if (sel === ".ws-video-stage") return this.stage;
      if (sel === "[hidden]") return this.hiddenAncestor ? {} : null;
      return null;
    },
    getClientRects() { return this.hiddenAncestor ? [] : [{}]; },
    replaceWith(other) {
      replacedNext = this;
      if (this.stage && this.stage.owner) this.stage.owner.video = other;
    },
  };
  return v;
}

// Container whose innerHTML setter materializes a fake <video> from the markup.
function makeContainer() {
  const c = {
    _html: "",
    video: null,
    get innerHTML() { return this._html; },
    set innerHTML(h) {
      this._html = h;
      const m = /<video class="ws-video-preview"[^>]*data-src="([^"]*)"/.exec(h);
      if (m) {
        const v = makeVideo(m[1].replace(/&amp;/g, "&"), { paused: true });
        v.stage = makeStage(c);
        this.video = v;
      } else {
        this.video = null;
      }
    },
    querySelector(sel) {
      if (sel === "video.ws-video-preview") return this.video;
      if (sel === ".ws-viewer-col") return this;
      return null;
    },
    querySelectorAll(sel) { return sel === "video.ws-video-preview" && this.video ? [this.video] : []; },
  };
  return c;
}
function makeButton(stage) {
  const listeners = {};
  return {
    tagName: "BUTTON",
    dataset: {},
    addEventListener(type, fn) { (listeners[type] = listeners[type] || []).push(fn); },
    click() { for (const fn of listeners.click || []) fn({ type: "click", preventDefault() {} }); },
    closest: (sel) => (sel === ".ws-video-stage" ? stage : null),
  };
}
// Stage whose innerHTML setter materializes a fake <video> / Retry button.
function makeStage(owner) {
  const classes = new Set();
  const stage = {
    owner,
    _html: "",
    video: null,
    retryBtn: null,
    get innerHTML() { return this._html; },
    set innerHTML(h) {
      this._html = h;
      this.retryBtn = h.includes("ws-video-retry") ? makeButton(stage) : null;
      const m = /<video class="ws-video-preview"[^>]*data-src="([^"]*)"/.exec(h);
      if (m) {
        const v = makeVideo(m[1].replace(/&amp;/g, "&"), { paused: true });
        v.stage = stage;
        this.video = v;
      } else {
        this.video = null;
      }
    },
    classList: {
      add: (...xs) => xs.forEach((x) => classes.add(x)),
      remove: (...xs) => xs.forEach((x) => classes.delete(x)),
      contains: (x) => classes.has(x),
    },
    querySelector(sel) {
      if (sel === ".ws-video-retry") return this.retryBtn;
      if (sel === "video.ws-video-preview") return this.video;
      if (sel === ".ws-video-fallback") return this._html.includes("ws-video-fallback") ? {} : null;
      return null;
    },
    insertAdjacentHTML(_pos, html) { this._html += html; },
  };
  return stage;
}

const col = makeContainer();
const host = { dataset: { podId: "p1" }, querySelector: (sel) => (sel === ".ws-viewer-col" ? col : null) };
const docVideos = [];
const sandbox = {
  console,
  document: {
    body: { tagName: "BODY" },
    documentElement: { tagName: "HTML" },
    querySelectorAll: (sel) => (sel === "video.ws-video-preview" ? docVideos : []),
  },
  fmtBytes: (n) => String(n) + " B",
  renderLineNumberedCode: () => "<pre>code</pre>",
  renderTruncatedBanner: () => "",
  renderMarkdown: (s) => s,
  sanitizeSVGCached: (s) => s,
  workspaceFilesHost: () => host,
  filesViewHost: () => host,
  filesViewPane: () => null,
  isSidebarFilesView: () => true,
  renderWorkspacePane: () => { throw new Error("unexpected full rebuild"); },
  $: () => null,
  applyWorkspaceSplit: () => {},
  isWorkspaceTerminalVisible: () => false,
  captureWorkspaceFocusWithin: () => null,
  restoreWorkspaceFocusWithin: () => {},
  WS_VIEWER_SCROLL_SEL: ".ws-viewer-scroll",
  wsSignature: () => "sig",
  applyWorkspacePaneClasses: () => {},
  hasPendingViewerTargetScroll: () => false,
  requestAnimationFrame: (fn) => fn(),
};
vm.createContext(sandbox);
vm.runInContext(process.env.SEC_ESC, sandbox);
vm.runInContext(process.env.SEC_INTERACTIVE, sandbox);
vm.runInContext(process.env.SEC_ICON, sandbox);
vm.runInContext(process.env.SEC_BODY, sandbox);
vm.runInContext(process.env.SEC_VIEWER, sandbox);
vm.runInContext(process.env.SEC_PAUSE, sandbox);
vm.runInContext(
  'function renderViewerContent(pod, ws) { return ws.file ? renderFileBody(ws, pod) : "<div class=\\"ws-empty\\">closed</div>"; }\n' +
  "function postProcessViewer(root, pod, ws) { bindWorkspaceVideoPreview(root, ws); }",
  sandbox
);

// ---- fileIcon: video containers (case-insensitive) ----
for (const n of ["clip.mp4", "a.webm", "B.MOV", "c.ogv", "d.M4V", "e.mkv", "Movie.Mp4"]) {
  assert.equal(vm.runInContext("fileIcon(" + JSON.stringify(n) + ")", sandbox), "🎬", n);
}
assert.equal(vm.runInContext('fileIcon("song.mp3")', sandbox), "📄");
assert.equal(vm.runInContext('fileIcon("pic.png")', sandbox), "🖼");
assert.equal(vm.runInContext('fileIcon("mp4.txt")', sandbox), "📄");

// ---- isFormOrInteractiveElement: Spacebar must not trigger PTT on media players ----
sandbox.__el = { tagName: "VIDEO", closest: () => null };
assert.equal(vm.runInContext("isFormOrInteractiveElement(__el)", sandbox), true, "VIDEO");
sandbox.__el = { tagName: "audio", closest: () => null };
assert.equal(vm.runInContext("isFormOrInteractiveElement(__el)", sandbox), true, "AUDIO");
// Child of a <video> (e.g. <track>/<source>) matches via closest("... video, audio ...").
let seenSel = "";
sandbox.__el = { tagName: "TRACK", closest: (sel) => { seenSel = sel; return /(^|,\s*)video(,|$)/.test(sel) ? {} : null; } };
assert.equal(vm.runInContext("isFormOrInteractiveElement(__el)", sandbox), true, "child of VIDEO");
assert.match(seenSel, /(^|,\s*)audio(,|$)/);
sandbox.__el = { tagName: "DIV", closest: () => null };
assert.equal(vm.runInContext("isFormOrInteractiveElement(__el)", sandbox), false, "plain DIV");

// ---- renderFileBody(kind: "video") ----
const file = {
  kind: "video",
  path: "/workspace/clips/clip.mp4",
  name: "clip.mp4",
  size: 2048,
  mtime: "2026-12-16T10:00:00Z",
  mime: "video/mp4",
  raw_url: "/api/pods/p1/files?path=%2Fworkspace%2Fclips%2Fclip.mp4",
};
sandbox.__ws = { file, fileCacheBust: 42 };
const html = vm.runInContext("renderFileBody(__ws, {})", sandbox);
const wantSrc = "/api/pods/p1/files?path=%2Fworkspace%2Fclips%2Fclip.mp4&amp;v=2026-12-16T10%3A00%3A00Z";
assert.ok(
  html.includes('<video class="ws-video-preview" controls preload="metadata" playsinline src="' + wantSrc + '"'),
  html
);
assert.ok(html.includes('title="clip.mp4"'), html);
assert.ok(html.includes('aria-label="Video preview: clip.mp4"'), html);
assert.ok(html.includes("ws-video-stage"), html);
assert.ok(html.includes("2048 B"), "size falls back to view.size: " + html);
assert.ok(!html.includes("onerror"), "no inline error handlers");
// Without mtime, fall back to size + cache-bust stamp.
sandbox.__ws2 = { file: Object.assign({}, file, { mtime: undefined }), fileCacheBust: 42 };
assert.ok(vm.runInContext("renderFileBody(__ws2, {})", sandbox).includes("&amp;v=2048_42"));
// Download fallback URL.
const fb = vm.runInContext("renderVideoFallback(__ws.file)", sandbox);
assert.ok(fb.includes('href="/api/pods/p1/files?path=%2Fworkspace%2Fclips%2Fclip.mp4&amp;download=1"'), fb);
assert.ok(fb.includes('download="clip.mp4"'), fb);
assert.ok(fb.includes("Preview unavailable — this video codec or format isn&#39;t supported by your browser."), fb);

// ---- Video "error" event swaps in the unsupported-codec fallback card ----
const v1 = makeVideo(file.raw_url + "&v=x");
v1.stage = makeStage(null);
sandbox.__root = { querySelector: (sel) => (sel === "video.ws-video-preview" ? v1 : null) };
vm.runInContext("bindWorkspaceVideoPreview(__root, __ws)", sandbox);
vm.runInContext("bindWorkspaceVideoPreview(__root, __ws)", sandbox); // idempotent
v1.fire("error");
assert.ok(v1.stage.classList.contains("is-error"));
assert.ok(v1.stage.innerHTML.includes("ws-video-fallback"), v1.stage.innerHTML);
assert.ok(v1.stage.innerHTML.includes("&amp;download=1"), v1.stage.innerHTML);
assert.ok(v1.stage.innerHTML.includes("Download Video"));
assert.equal(v1.paused, true, "errored video paused");
assert.equal(v1.getAttribute("src"), null, "errored video src released");
assert.equal(sandbox.__ws._videoErrorSrc, file.raw_url + "&v=x");
assert.ok(v1.stage.retryBtn, "unsupported-codec card offers Retry");
// Retry clears the remembered failure and mounts a fresh, bound <video>.
v1.stage.retryBtn.click();
assert.equal(sandbox.__ws._videoErrorSrc, "", "retry clears remembered failure");
assert.ok(!v1.stage.classList.contains("is-error"));
assert.ok(v1.stage.video, "retry mounts a new video");
assert.equal(v1.stage.video.dataset.bound, "1", "retry re-binds error handling");
assert.ok(v1.stage.video.getAttribute("src").includes("&v=2026-12-16T10%3A00%3A00Z"));

// MEDIA_ERR_SRC_NOT_SUPPORTED (4): unsupported-codec card, failure remembered.
const v4 = makeVideo("/api/pods/p1/files?path=c&v=4");
v4.stage = makeStage(null);
v4.error = { code: 4 };
sandbox.__ws5 = { file };
sandbox.__root4 = { querySelector: () => v4 };
vm.runInContext("bindWorkspaceVideoPreview(__root4, __ws5)", sandbox);
assert.ok(v4.stage.innerHTML.includes("isn&#39;t supported by your browser"), v4.stage.innerHTML);
assert.ok(v4.stage.innerHTML.includes("&amp;download=1"));
assert.equal(sandbox.__ws5._videoErrorSrc, "/api/pods/p1/files?path=c&v=4");

// MEDIA_ERR_NETWORK (2): load-error card with Retry + Download, not remembered.
const vn = makeVideo("/api/pods/p1/files?path=n&v=1");
vn.stage = makeStage(null);
sandbox.__ws6 = { file };
sandbox.__root6 = { querySelector: () => vn };
vm.runInContext("bindWorkspaceVideoPreview(__root6, __ws6)", sandbox);
vn.error = { code: 2 };
vn.fire("error");
const netHTML = vn.stage.innerHTML;
assert.ok(netHTML.includes("Could not load video preview — check your connection or Pod status."), netHTML);
assert.ok(!netHTML.includes("isn&#39;t supported"), netHTML);
assert.ok(netHTML.includes("ws-video-retry") && netHTML.includes("Retry"), netHTML);
assert.ok(netHTML.includes("&amp;download=1"), netHTML);
assert.equal(sandbox.__ws6._videoErrorSrc, undefined, "network errors are not remembered");
assert.equal(vn.getAttribute("src"), null, "failed video released");
vn.stage.retryBtn.click();
const vRetry = vn.stage.video;
assert.ok(vRetry && vRetry !== vn, "retry reloads with a fresh video element");
assert.ok(!vn.stage.classList.contains("is-error"));
assert.ok(vRetry.getAttribute("src"), "retried video has a source");
// Re-render for the same failed source keeps the fallback (no broken black player).
sandbox.__ws3 = { file, _videoErrorSrc: file.raw_url + "&v=" + encodeURIComponent(file.mtime) };
const failedHTML = vm.runInContext("renderFileBody(__ws3, {})", sandbox);
assert.ok(failedHTML.includes("ws-video-fallback") && !failedHTML.includes("<video"), failedHTML);
// A remembered-failure card rendered directly still gets a working Retry.
const cachedStage = makeStage(null);
cachedStage.innerHTML = vm.runInContext("renderFileBody(__ws3, {})", sandbox);
sandbox.__cachedStage = cachedStage;
vm.runInContext("bindWorkspaceVideoPreview(__cachedStage, __ws3)", sandbox);
assert.ok(cachedStage.retryBtn && cachedStage.retryBtn.dataset.bound === "1", "cached card Retry bound");
cachedStage.retryBtn.click();
assert.equal(sandbox.__ws3._videoErrorSrc, "");
assert.ok(cachedStage.video, "cached card retry mounts video");
// An error raised by our own release (empty src) is ignored.
const v2 = makeVideo("/x");
v2.stage = makeStage(null);
sandbox.__ws4 = { file };
sandbox.__root2 = { querySelector: () => v2 };
vm.runInContext("bindWorkspaceVideoPreview(__root2, __ws4)", sandbox);
v2.removeAttribute("src");
v2.fire("error");
assert.equal(v2.stage.innerHTML, "");
assert.equal(sandbox.__ws4._videoErrorSrc, undefined);
// Audio-only decode (no picture) keeps the player and adds a download notice.
const v3 = makeVideo("/y");
v3.stage = makeStage(null);
v3.videoWidth = 0;
v3.videoHeight = 0;
sandbox.__root3 = { querySelector: () => v3 };
vm.runInContext("bindWorkspaceVideoPreview(__root3, { file: __ws.file })", sandbox);
v3.fire("loadedmetadata");
assert.ok(v3.stage.classList.contains("has-notice"));
assert.ok(v3.stage.innerHTML.includes("No video picture could be decoded"));
assert.equal(v3.getAttribute("src"), "/y", "player kept for audio");

// ---- Cleanup on navigation / close via renderWorkspaceViewer ----
const pod = { id: "p1" };
sandbox.__pod = pod;
sandbox.__wsv = { file, fileCacheBust: 1 };
vm.runInContext("renderWorkspaceViewer(__pod, __wsv)", sandbox);
const first = col.video;
assert.ok(first, "video rendered");
first.paused = false; // playing
// Same file re-render (e.g. signature change): live element is re-adopted, not reloaded.
sandbox.__wsv.fileCacheBust = 2;
vm.runInContext("renderWorkspaceViewer(__pod, __wsv)", sandbox);
assert.equal(col.video, first, "same-source video element re-adopted");
assert.ok(replacedNext && replacedNext !== first, "rebuild parsed a replacement video");
assert.equal(replacedNext.getAttribute("src"), null, "detached replacement video src released");
assert.ok(replacedNext.loadCalls >= 1, "detached replacement video load() called to abort preload");
assert.equal(first.pauseCalls, 0);
assert.equal(first.paused, false, "playback continues across rebuild");
// Navigate to another file: old video paused + unloaded.
sandbox.__wsv.file = { kind: "text", path: "/workspace/a.txt", name: "a.txt", content: "hi", total_size: 2, raw_url: "/r" };
vm.runInContext("renderWorkspaceViewer(__pod, __wsv)", sandbox);
assert.equal(col.video, null);
assert.equal(first.paused, true, "old video paused on navigate");
assert.equal(first.getAttribute("src"), null, "old video src removed on navigate");
assert.ok(first.loadCalls >= 1, "old video load() called to release resource");
// Switching to a different video also releases the previous one.
sandbox.__wsv.file = file;
vm.runInContext("renderWorkspaceViewer(__pod, __wsv)", sandbox);
const second = col.video;
second.paused = false;
sandbox.__wsv.file = Object.assign({}, file, { path: "/workspace/b.webm", name: "b.webm", raw_url: "/api/pods/p1/files?path=b" });
vm.runInContext("renderWorkspaceViewer(__pod, __wsv)", sandbox);
assert.notEqual(col.video, second);
assert.equal(second.paused, true);
assert.equal(second.getAttribute("src"), null);
// Closing the viewer releases the active video.
const third = col.video;
third.paused = false;
sandbox.__wsv.file = null;
vm.runInContext("renderWorkspaceViewer(__pod, __wsv)", sandbox);
assert.equal(third.paused, true, "video paused on close");
assert.equal(third.getAttribute("src"), null, "video src removed on close");

// ---- Hidden/parked viewer pauses playback ----
const visible = makeVideo("/v", { paused: false });
const parked = makeVideo("/p", { paused: false, hidden: true });
docVideos.push(visible, parked);
vm.runInContext("pauseHiddenWorkspaceVideos()", sandbox);
assert.equal(visible.paused, false);
assert.equal(parked.paused, true);
console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(
		os.Environ(),
		"SEC_ESC="+escSection,
		"SEC_INTERACTIVE="+interactiveSection,
		"SEC_ICON="+iconSection,
		"SEC_BODY="+bodySection,
		"SEC_VIEWER="+viewerSection,
		"SEC_PAUSE="+pauseSection,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("workspace video preview VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
