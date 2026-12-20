package ui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Webview tiles, "Restore views", the dot on a Pod's row and the services
// panel, run in a VM with the real app.js code (section 9c, the Preview and
// Webview tiles sections and the services panel) and the real tiles.js and
// podservices.js: a view opens through the preview proxy at its own port and
// path and keeps nothing in this browser's storage; a stopped service shows
// Start (editor only), which calls the services API; a hidden tile lets go of
// its ticket and keepalive; a Live Chrome view shares the Pod's Chrome with
// the Preview tiles by "Show here" while an iframe view is left alone, and a
// bot's show_preview never lands in a Webview tile; pod_services events keep
// tiles live; members who are not the owner see no page, no port and no log.
func TestWebviewTilesVM(t *testing.T) {
	get := func(path string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d", path, rec.Code)
		}
		return rec.Body.String()
	}
	appJS := get("/app.js")
	podservicesJS := exportKeywordRE.ReplaceAllString(get("/podservices.js"), "")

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

	// Wiring the VM below cannot reach.
	for _, want := range []string{
		`import { normalizePodServices, configuredViewNames, applyPodServicesEvent, webviewPage, viewTitle, describeService, planPodServicesFromList, ownerNeedsFullServices, shaderViewStepView } from "/podservices.js";`,
		"case \"pod_services\":\n      handlePodServicesEvent(ev);",
		"  syncPreviewTiles();\n  syncPodViewDots();",
		"reconcileWebviewTileEl(tileEl, leaf, pod);",
		"if (leaf.kind === \"webview\") return renderWebviewTileHeadHTML(leaf, pod, podName);",
		"missing.length ? contextMenuItemHTML(`Restore views (${missing.length})`, \"restore-pod-views\"",
		"podViewsDotHTML(pod)}",
		"forgetPodServices(podId);",
		"fetchMissingPodServices();",
		"if (sseEverConnected) refreshAllPodServices();",
		"if (prevLocked && !nowLocked) void fetchPodServices(podId);",
		"${renderPodServicesPanel(podId)}",
		"case \"webview-action\":\n      void runWebviewTileAction(el.dataset.tileId);",
		"case \"restore-pod-views\":\n      restorePodViews(el.dataset.podId);",
		"function otherTileWorkspaceRoots() {",
		"const missing = locked || typeof missingPodViewNames !== \"function\" ? [] : missingPodViewNames(pod.id);",
		"    // Its Webview tiles are gone: a view open only there gets the dot back.\n    if (typeof syncPodViewDots === \"function\") syncPodViewDots();",
		"  // Another tab opened or closed a Webview tile in a workspace not shown here.\n  if (typeof syncPodViewDots === \"function\") syncPodViewDots();",
		"const value = JSON.stringify(tileWorkspacesForStorage(next));",
		"isKnownTileWorkspacesVersion(parsed.v)",
		"(leaf.kind !== \"preview\" && leaf.kind !== \"webview\")) continue;",
	} {
		if !strings.Contains(appJS, want) {
			t.Errorf("app.js is missing %q", want)
		}
	}
	if shell := slice("function createToolTileShellEl(leaf)", "function terminalTileDotState("); !strings.Contains(shell, `webview-tile-host" data-preview-view=`) {
		t.Error("a Webview tile's host must be a Preview host (data-preview-view) so it is disposed like one")
	}

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the Webview tiles VM test")
	}
	code := strings.Join([]string{
		tilesScriptForVM(t),
		podservicesJS,
		slice("// The Pod a tool leaf shows now", "// Re-points tool tiles that follow"),
		slice("// What a tool tile is called in its title bar", "function createToolTileShellEl(leaf)"),
		slice("// A Webview tile's title bar:", "function updateToolTileHeadEl("),
		slice("// 9c. Pod Preview", "function observeTerminalResize(ctrl)"),
		slice("// ---- Preview tiles ----", "// The Preview tiles of visibleLeaves"),
		slice("// ---- The Pod's services panel (Container tab)", "// ---------------------------------------------------------------------------\n// 9a1b."),
	}, "\n")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const pods = [
  { id: "p1", slug: "web", member_role: "owner" },
  { id: "p2", slug: "shared", member_role: "editor" },
  { id: "p3", slug: "seen", member_role: "viewer" },
];
const locked = new Set();
const apiCalls = [];
const intervals = new Map();
let nextId = 1;
const sockets = [];
const calls = { renders: 0, unlock: 0, narrowShown: [], persisted: 0 };
class FakeWS {
  constructor(url) { this.url = url; this.readyState = 1; this.sent = []; this.closed = false; sockets.push(this); }
  send(m) { this.sent.push(JSON.parse(m)); }
  close() { this.readyState = 3; this.closed = true; }
}
FakeWS.OPEN = 1;
class FakeRO { constructor() {} observe() {} disconnect() {} }
const storage = new Map([["ratchet.podPreview.p1", JSON.stringify({ port: 3000, path: "/app" })]]);
const storageWrites = [];
function mkHost(viewId) {
  const frame = { _src: "", contentWindow: {}, hidden: false, get src() { return this._src; }, set src(v) { this._src = v; }, getAttribute(k) { return k === "src" ? this._src || null : null; } };
  const parts = {
    "iframe.pod-preview-frame": frame,
    ".pod-preview-overlay": { innerHTML: "", hidden: true },
    ".pod-preview-bookmarks": { innerHTML: "", hidden: true, querySelector: () => null },
    ".pod-preview-body": { dataset: {} },
    "form.pod-preview-bar": { elements: { port: { value: "", focus() {} }, path: { value: "/" } } },
    ".pod-preview-stage": { clientWidth: 800, clientHeight: 600, classList: { add() {}, remove() {}, toggle() {} } },
    "canvas.pod-preview-canvas": { width: 1, height: 1, hidden: false, addEventListener() {}, getContext: () => null },
  };
  return {
    dataset: { previewView: viewId }, hidden: false, isConnected: true, _html: "", built: false, frame,
    get innerHTML() { return this._html; },
    set innerHTML(v) { this._html = v; this.built = v.includes("pod-preview-frame"); if (this.built) frame._src = ""; },
    querySelector(sel) {
      if (sel === ".pod-preview-elsewhere") return this._html.includes("pod-preview-elsewhere") ? {} : null;
      return this.built ? parts[sel] || null : null;
    },
  };
}
const mounted = new Map();
const anchorEls = new Map();
const dots = [];
const otherRoots = [];
const panels = [];
const timeouts = [];
const full = (over = {}) => ({
  pod_id: "p1", container_running: true, config_path: "/workspace/etc/services.toml", config_found: true, config_known: true,
  services: [
    { name: "web", state: "running", port: 8000, restart: "on-failure", autostart: true, restarts: 1, last_exit_code: 143, log_path: "/workspace/var/log/services/web.log" },
    { name: "api", state: "stopped", port: 8001, restart: "on-failure", autostart: false },
  ],
  views: [
    { name: "site", title: "Site", mode: "iframe", service: "web", port: 8000, path: "/" },
    { name: "docs", title: "Docs", mode: "iframe", service: "api", port: 8001, path: "/index.html" },
    { name: "live", title: "Live", mode: "chrome", service: "web", port: 8000, path: "/dash" },
  ],
  ...over,
});
let servicesBody = full();
const sb = {
  state: { pods, tileRoot: null, focusedTileId: "c1", focusedToolTileId: "", podPreviewEnabled: true, podPreviewCdpEnabled: true, tileCollapsed: false, podServices: new Map() },
  isPodLocked: (p) => Boolean(p && locked.has(p.id)),
  isPodOwner: (p) => Boolean(p && p.member_role === "owner"),
  isPodEditorOrOwner: (p) => Boolean(p && (p.member_role === "owner" || p.member_role === "editor")),
  tileFollowPodId: () => "p1",
  esc: (s) => String(s ?? "").replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;"),
  escAttr: (s) => String(s ?? "").replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;"),
  storageGet: (k) => storage.get(k) || null,
  storageSet: (k, v) => { storageWrites.push(k); storage.set(k, v); },
  toast() {},
  setInterval: (fn) => { const id = nextId++; intervals.set(id, fn); return id; },
  clearInterval: (id) => intervals.delete(id),
  setTimeout: (fn) => { timeouts.push(fn); return timeouts.length; }, clearTimeout() {},
  fetch: async () => ({ ok: true }),
  api: (url, opts) => {
    apiCalls.push(url + (opts && opts.method ? " " + opts.method : ""));
    if (url.endsWith("/preview")) return Promise.resolve({ enabled: true, origin_template: "https://{port}.preview.test" });
    if (url.endsWith("/preview/sessions")) return Promise.resolve({ origin: "https://x.preview.test", url: "https://x.preview.test/enter?" + url.split("/")[3] + "&" + opts.body.port + opts.body.path });
    if (url === "/api/pods/p1/services") return Promise.resolve(servicesBody);
    if (url.endsWith("/services/api/start")) {
      servicesBody = full({ services: full().services.map((s) => (s.name === "api" ? { ...s, state: "running" } : s)) });
      return Promise.resolve(servicesBody);
    }
    return Promise.resolve({});
  },
  WebSocket: FakeWS,
  ResizeObserver: FakeRO,
  window: { location: { protocol: "https:", host: "app.test" }, devicePixelRatio: 1, addEventListener() {}, innerWidth: 1440, innerHeight: 900 },
  sidebarCollapsed: () => false,
  tileGridHeightPx: () => 848,
  document: {
    activeElement: null,
    addEventListener() {},
    body: { classList: { toggle() {}, contains: () => false } },
    querySelector: (sel) => (sel.startsWith("[data-pod-services-panel=") ? panels.find((p) => sel.includes('"' + p.podId + '"')) || null : null),
    querySelectorAll: (sel) => (sel === "[data-pod-views-dot]" ? dots : sel.startsWith("[data-pod-services-panel=") ? panels.filter((p) => sel.includes('"' + p.podId + '"')) : []),
  },
  CSS: { escape: (s) => s },
  otherTileWorkspaceRoots: () => otherRoots.slice(),
  getVisibleTileLeaves: () => run("collectTileLeaves")(sb.state.tileRoot).filter((l) => !mounted.has(l.id) || mounted.get(l.id).host.isConnected),
  placeToolTileBeside: () => "N",
  syncTileFocusClasses() {},
  revealToolTile() {},
  showNarrowTile(id) { calls.narrowShown.push(id); },
  openUnlockPodModal() { calls.unlock++; },
  isDemoMode: () => false,
  getTileElById: (id) => (mounted.has(id) ? mounted.get(id).el : anchorEls.get(id) || null),
  updateToolTileHeadEl() {},
  persistTileLayout() { calls.persisted++; },
  noteTileLayoutChange() {},
  applyTileLayoutMode: () => null,
  renderMain() {
    calls.renders++;
    const inTree = new Set(run("collectTileLeaves")(sb.state.tileRoot).map((l) => l.id));
    for (const m of mounted.values()) {
      if (!m.host.isConnected || !inTree.has(m.leaf.id)) continue;
      const pod = pods.find((p) => p.id === run("toolTilePodId")(m.leaf)) || null;
      if (m.leaf.kind === "webview") run("reconcileWebviewTileEl")(m.el, m.leaf, pod);
      else run("reconcilePreviewTileEl")(m.el, m.leaf, pod);
    }
    run("syncPreviewTiles")();
  },
};
vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
const run = (src) => vm.runInContext(src, sb);
const flush = async () => { for (let i = 0; i < 8; i++) await new Promise((r) => setImmediate(r)); };
const ctrl = (id) => run("podPreviewCtrls").get(id);
const leafOf = (id) => run("findTileLeafById")(sb.state.tileRoot, id);
const chat = { type: "leaf", id: "c1", botId: "bot1", podId: "p1" };
function mountTile(leaf) {
  const host = mkHost(leaf.id);
  const el = { querySelector: (s) => (s === ".webview-tile-host" || s === ".preview-tile-host" ? host : null) };
  mounted.set(leaf.id, { leaf, el, host });
  return host;
}
const page = (host) => (host._html.match(/data-webview-page="([a-z-]+)"/) || [])[1] || (host.built ? "frame" : "");
const sessions = () => apiCalls.filter((u) => u.endsWith("/preview/sessions POST"));

(async () => {
  sb.state.tileRoot = chat;
  // ---- The Pod's services are read; nothing opens by itself, the dot shows.
  await run("fetchPodServices")("p1");
  assert.equal(run("collectTileLeaves")(sb.state.tileRoot).length, 1, "nothing opens by itself");
  assert.deepEqual([...run("missingPodViewNames")("p1")], ["site", "docs", "live"]);
  const dotHTML = run("podViewsDotHTML")(pods[0]);
  assert.ok(!dotHTML.includes(" hidden"), "the dot shows: " + dotHTML);
  assert.ok(dotHTML.includes("3 configured views not open"), dotHTML);
  const dot = { dataset: { podViewsDot: "p1" }, hidden: true, title: "", setAttribute() {} };
  dots.push(dot);
  run("syncPodViewDots")();
  assert.equal(dot.hidden, false, "the dot follows the views");

  // ---- Workspaces: the dot shows while a view is open in no workspace;
  // Restore (and its count) is about the shown workspace only.
  otherRoots.push({ type: "leaf", id: "ow1", kind: "webview", podId: "p1", view: "site" });
  assert.deepEqual([...run("podViewsOpenNowhere")("p1")], ["docs", "live"], "site is open in another workspace");
  assert.deepEqual([...run("missingPodViewNames")("p1")], ["site", "docs", "live"], "but Restore still offers it here");
  assert.ok(run("podViewsDotHTML")(pods[0]).includes("2 configured views not open in any workspace"));
  otherRoots.push({ type: "split", id: "os", dir: "vertical", ratio: 0.5, a: { type: "leaf", id: "ow2", kind: "webview", podId: "p1", view: "docs" }, b: { type: "leaf", id: "ow3", kind: "webview", podId: "p2", view: "live" } });
  run("syncPodViewDots")();
  assert.equal(dot.hidden, false, "another Pod's tile of the same name does not count");
  otherRoots.push({ type: "leaf", id: "ow4", kind: "webview", podId: "p1", view: "live" });
  run("syncPodViewDots")();
  assert.equal(dot.hidden, true, "every view is open somewhere: no dot");
  assert.ok(run("podViewsDotHTML")(pods[0]).includes(" hidden"));
  assert.equal(run("missingPodViewNames")("p1").length, 3, "Restore here still has 3");
  run("setPodServicesSnapshot")("p1", full());
  const wsPanel = run("podServicesPanelInnerHTML")("p1");
  assert.ok(wsPanel.includes("open in another workspace") && !wsPanel.includes("· not open"), wsPanel);
  otherRoots.length = 0;
  run("syncPodViewDots")();
  assert.equal(dot.hidden, false, "that workspace closed: the dot is back");

  // ---- Restore views: one tile per view, beside the focused tile; a second Restore adds nothing.
  const added = [...run("restorePodViews")("p1")];
  assert.equal(added.length, 3);
  const views = added.map((id) => leafOf(id));
  assert.deepEqual(views.map((l) => l.kind + ":" + l.podId + ":" + l.view), ["webview:p1:site", "webview:p1:docs", "webview:p1:live"]);
  assert.ok(views.every((l) => !l.follow), "Webview tiles never follow");
  assert.equal(sb.state.focusedToolTileId, added[0]);
  assert.ok(calls.persisted > 0, "the layout is saved");
  assert.deepEqual([...run("missingPodViewNames")("p1")], []);
  run("syncPodViewDots")();
  assert.equal(dot.hidden, true, "no dot once every view has a tile");
  assert.deepEqual([...run("restorePodViews")("p1")], [], "nothing left to restore");
  const [W, D, L] = views;

  // ---- An iframe view opens at its own port and path; nothing is kept in storage.
  const hostW = mountTile(W);
  const hostD = mountTile(D);
  sb.renderMain();
  await flush();
  const pvW = ctrl(W.id);
  assert.equal(pvW.podId, "p1");
  assert.equal(pvW.webview.port, 8000);
  assert.equal(pvW.mode, "iframe");
  assert.equal(pvW.viewportMode, "responsive");
  assert.ok(hostW.frame.src.endsWith("&8000/"), "the frame shows the view's port and path: " + hostW.frame.src);
  assert.ok(pvW.keepaliveTimer, "a shown view keeps its ticket alive");
  assert.deepEqual(storageWrites, [], "a Webview tile writes nothing to storage");
  assert.equal(run("readPodPreviewForm")(pvW).port, 8000, "its target is the view's, not a form's");

  // ---- A stopped service: the state, and Start for the owner (an editor); Start calls the API.
  assert.equal(page(hostD), "service-down");
  assert.ok(hostD._html.includes('data-webview-action="start-service"') && hostD._html.includes("Start api"), hostD._html);
  assert.ok(!sessions().some((u) => u.includes("8001")), "no ticket for a view that is not running");
  await run("runWebviewTileAction")(D.id);
  await flush();
  assert.ok(apiCalls.includes("/api/pods/p1/services/api/start POST"), apiCalls.join(" | "));
  assert.ok(hostD.frame.src.endsWith("&8001/index.html"), "the started view opens: " + hostD.frame.src);

  // ---- ↻ reloads the page (a new ticket) when it is live.
  const before = sessions().length;
  run("reloadWebviewTile")(W.id);
  await flush();
  assert.equal(sessions().length, before + 1, "reload mints a new ticket for the view");
  // The overlay's "Try again" (Preview's reload) also opens the view's own target, whatever its hidden form says.
  hostW.querySelector("form.pod-preview-bar").elements.port.value = "";
  run("reloadPodPreview")(pvW);
  await flush();
  assert.equal(sessions().length, before + 2, "Try again reloads the view");

  // ---- A hidden (tucked, narrow) tile lets go of its ticket and keepalive.
  hostD.isConnected = false;
  sb.renderMain();
  await flush();
  assert.equal(ctrl(D.id).podId, "", "a hidden view lets go of its Pod");
  assert.equal(ctrl(D.id).keepaliveTimer, null, "and of its keepalive");
  assert.equal(hostD.frame.src, "about:blank", "its frame is blank");
  assert.ok(pvW.keepaliveTimer, "the shown view keeps its own");
  hostD.isConnected = true;

  // ---- A Live Chrome view shares the Pod's one Chrome with a Preview tile.
  const P = { type: "leaf", id: "P", kind: "preview", podId: "p1" };
  sb.state.tileRoot = { type: "split", id: "s0", dir: "horizontal", ratio: 0.5, a: sb.state.tileRoot, b: P };
  mountTile(P);
  ctrl("P") || run("getPodPreviewCtrl")("P");
  Object.assign(ctrl("P"), { mode: "cdp", modeExplicit: true });
  sb.renderMain();
  await flush();
  assert.equal(ctrl("P").podId, "p1", "the Preview tile shows p1's Chrome");
  const hostL = mountTile(L);
  sb.renderMain();
  await flush();
  assert.ok(hostL._html.includes("Live Chrome is shown in another tile") && hostL._html.includes("pod-preview-show-here"), "the view offers Show here: " + hostL._html);
  assert.equal(ctrl(L.id).podId, "", "it holds no Chrome connection");
  assert.equal(pvW.podId, "p1", "an iframe view is not part of the hand-over");
  run("showPodPreviewHere")(L.id, "p1");
  await flush();
  const open = sockets.filter((s) => !s.closed);
  assert.equal(open.length, 1, "never two live views of one Chrome");
  assert.ok(open[0].url.includes("port=8000") && open[0].url.includes("path=%2Fdash"), "the view loads its own page: " + open[0].url);
  assert.equal(ctrl("P").podId, "", "the Preview tile let go");
  assert.equal(pvW.podId, "p1", "the iframe view is still live");
  assert.equal(run("podPreviewHandoffs").get("p1").at, 0, "the Preview tile will load its own page, not join the view's");
  // A bot's show_preview goes to the Preview tile, never into the Webview tile.
  assert.equal(run("podPreviewViewForShow")("p1"), ctrl("P"), "show_preview lands in the Preview tile");
  // "Show here" in the Preview tile: it loads its own page again rather than joining the view's.
  run("showPodPreviewHere")("P", "p1");
  await flush();
  const openP = sockets.filter((s) => !s.closed);
  assert.equal(openP.length, 1, "one live Chrome view");
  assert.ok(openP[0].url.includes("port=3000") && openP[0].url.includes("path=%2Fapp"), "the Preview tile navigates to its own page: " + openP[0].url);
  assert.equal(ctrl(L.id).podId, "", "the view let go");
  assert.ok(hostL._html.includes("pod-preview-show-here"), "and offers Show here again");

  // ---- pod_services events: a removed view says so (Close); a lock forgets the snapshot.
  run("handlePodServicesEvent")({ type: "pod_services", pod_id: "p1", payload: { pod_id: "p1", container_running: true, config_known: true, services: servicesBody.services.map(({ name, state }) => ({ name, state })), views: [{ name: "site", title: "Site", mode: "iframe", service: "web" }, { name: "live", title: "Live", mode: "chrome", service: "web" }] } });
  await flush();
  assert.equal(page(hostD), "gone");
  assert.ok(hostD._html.includes('data-action="close-tile"') && hostD._html.includes("no longer configured"), hostD._html);
  assert.equal(pvW.podId, "p1", "the other views stay");
  assert.equal(run("state").podServices.get("p1").views.find((v) => v.name === "site").port, 8000, "the owner's ports are kept from the GET");
  run("handlePodServicesEvent")({ type: "pod_services", pod_id: "p1", payload: { pod_id: "p1", locked: true, services: [], views: [] } });
  assert.equal(run("state").podServices.has("p1"), false, "a locked Pod's snapshot is dropped");
  sb.renderMain();
  await flush();
  assert.equal(pvW.podId, "", "no page without a snapshot");
  locked.add("p1");
  sb.renderMain();
  assert.equal(page(hostW), "locked");
  assert.ok(hostW._html.includes('data-action="open-unlock-pod"'), hostW._html);
  locked.delete("p1");
  // An owner's event-only snapshot asks for the full one.
  run("state").podServices.set("p1", run("normalizePodServices")({ pod_id: "p1", container_running: true, config_known: true, services: [], views: [] }));
  apiCalls.length = 0;
  run("handlePodServicesEvent")({ type: "pod_services", pod_id: "p1", payload: { pod_id: "p1", container_running: true, config_known: true, services: [], views: [] } });
  assert.ok(apiCalls.includes("/api/pods/p1/services"), "the owner reads the full status: " + apiCalls.join(" | "));
  await flush();

  // ---- Members who are not the owner: no page, no port, no log; Start only for an editor.
  const live = (podId, apiState) => ({ pod_id: podId, container_running: true, config_known: true,
    services: [{ name: "web", state: "running" }, { name: "api", state: apiState }],
    views: [{ name: "site", title: "Site", mode: "iframe", service: "web" }, { name: "docs", title: "Docs", mode: "iframe", service: "api" }] });
  run("setPodServicesSnapshot")("p2", live("p2", "stopped"));
  run("setPodServicesSnapshot")("p3", live("p3", "stopped"));
  const E1 = run("createToolTileLeaf")("webview", "p2", { view: "site" });
  const E2 = run("createToolTileLeaf")("webview", "p2", { view: "docs" });
  const V2 = run("createToolTileLeaf")("webview", "p3", { view: "docs" });
  sb.state.tileRoot = { type: "split", id: "s9", dir: "horizontal", ratio: 0.5, a: { type: "split", id: "s8", dir: "horizontal", ratio: 0.5, a: E1, b: E2 }, b: V2 };
  mounted.clear();
  const hE1 = mountTile(E1), hE2 = mountTile(E2), hV2 = mountTile(V2);
  apiCalls.length = 0;
  sb.renderMain();
  await flush();
  assert.equal(page(hE1), "not-owner");
  assert.ok(!hE1.built, "no page for a non-owner");
  assert.equal(page(hE2), "service-down");
  assert.ok(hE2._html.includes("Start api"), "an editor may start the service");
  assert.equal(page(hV2), "service-down");
  assert.ok(!hV2._html.includes("webview-action") && hV2._html.includes("An editor of this Pod can start it"), hV2._html);
  assert.ok(!apiCalls.some((u) => u.includes("/preview")), "nothing of Preview is asked for: " + apiCalls.join(" | "));
  // The title bar: no follow switch; ↗ only for the owner with a preview domain.
  const headOwner = run("renderWebviewTileHeadHTML")(W, pods[0], "web");
  const headViewer = run("renderWebviewTileHeadHTML")(V2, pods[2], "seen");
  assert.ok(headOwner.includes("webview-open-tab") && headOwner.includes("webview-reload") && headOwner.includes("close-tile"));
  assert.ok(!headOwner.includes("tile-toggle-follow"), "a Webview tile never follows");
  assert.ok(!headViewer.includes("webview-open-tab"), "↗ is the owner's");
  assert.ok(headViewer.includes(">Docs<"), "the view's title names the tile");

  // ---- The services panel: what each role sees and may do.
  run("setPodServicesSnapshot")("p1", full());
  const ownerPanel = run("podServicesPanelInnerHTML")("p1");
  for (const want of ["8000", "on-failure (1 restart)", "code 143", "pod-service-log-toggle", 'data-op="restart"', 'data-op="start"', "pod-services-reload", ":8001/index.html"]) {
    assert.ok(ownerPanel.includes(want), "owner panel has " + want);
  }
  const editorPanel = run("podServicesPanelInnerHTML")("p2");
  assert.ok(editorPanel.includes('data-op="stop"') && editorPanel.includes('data-op="start"') && editorPanel.includes("pod-services-reload"), "an editor may act");
  assert.ok(!editorPanel.includes("pod-service-log-toggle") && !editorPanel.includes("<th>Port</th>"), "but sees no log and no ports");
  const viewerPanel = run("podServicesPanelInnerHTML")("p3");
  assert.ok(!viewerPanel.includes('data-action="pod-service-action"') && !viewerPanel.includes("pod-services-reload") && !viewerPanel.includes("pod-service-log-toggle"), "a viewer only reads: " + viewerPanel);
  assert.ok(viewerPanel.includes("Docs") && viewerPanel.includes("stopped"), "a viewer sees states and views");
  // An invalid file: the owner reads the error, others are told only that it has one.
  run("setPodServicesSnapshot")("p1", full({ config_error: "line 3: bad <name>", views: [], services: [] }));
  assert.ok(run("podServicesPanelInnerHTML")("p1").includes("line 3: bad &lt;name&gt;"), "the owner reads the error, escaped");
  run("setPodServicesSnapshot")("p3", { ...live("p3", "stopped"), config_invalid: true, views: [] });
  const vInvalid = run("podServicesPanelInnerHTML")("p3");
  assert.ok(vInvalid.includes("the Pod's owner sees which"), vInvalid);
  // The panel repaints itself on a change, and an action posts the services API.
  const panel = { podId: "p2", dataset: {}, innerHTML: "", querySelectorAll: () => [] };
  panels.push(panel);
  run("setPodServicesSnapshot")("p2", live("p2", "running"));
  assert.ok(panel.innerHTML.includes('data-op="stop"'), "the panel follows the snapshot");
  apiCalls.length = 0;
  await run("runPodServicesAction")("p2", "api", "stop");
  assert.deepEqual(apiCalls, ["/api/pods/p2/services/api/stop POST"]);
  apiCalls.length = 0;
  await run("runPodServicesAction")("p3", "api", "start");
  assert.deepEqual(apiCalls, [], "a viewer cannot act");

  // An event carries states only: an owner's shown panel fetches the full
  // status again (once, after a second), a hidden panel and members do not.
  const liveViews = full().views.map(({ name, title, mode, service }) => ({ name, title, mode, service }));
  const stateEvent = (podId, webState) => ({ pod_id: podId, payload: { pod_id: podId, container_running: true, config_known: true,
    services: [{ name: "web", state: webState }, { name: "api", state: "stopped" }], views: podId === "p1" ? liveViews : [] } });
  const servicesGets = () => apiCalls.filter((u) => /^\/api\/pods\/p\d\/services$/.test(u));
  const runTimeouts = () => { const fns = timeouts.splice(0); for (const fn of fns) fn(); };
  servicesBody = full();
  run("setPodServicesSnapshot")("p1", full());
  panels.push({ podId: "p1", dataset: {}, innerHTML: "", querySelectorAll: () => [] });
  timeouts.length = 0;
  apiCalls.length = 0;
  run("handlePodServicesEvent")(stateEvent("p1", "exited"));
  run("handlePodServicesEvent")(stateEvent("p1", "backoff"));
  assert.deepEqual(servicesGets(), [], "no GET at once: " + apiCalls.join(" | "));
  assert.equal(run("state.podServices.get('p1').services[0].lastExitCode"), 143, "details are kept until the GET");
  runTimeouts();
  await flush();
  assert.deepEqual(servicesGets(), ["/api/pods/p1/services"], "one GET for the shown panel: " + apiCalls.join(" | "));
  // The same states again: nothing went stale.
  apiCalls.length = 0;
  run("handlePodServicesEvent")(stateEvent("p1", "running"));
  runTimeouts();
  await flush();
  apiCalls.length = 0;
  run("handlePodServicesEvent")(stateEvent("p1", "running"));
  runTimeouts();
  await flush();
  assert.deepEqual(servicesGets(), [], "unchanged states fetch nothing");
  // No panel shown: no GET.
  panels.splice(panels.findIndex((p) => p.podId === "p1"), 1);
  run("handlePodServicesEvent")(stateEvent("p1", "failed"));
  runTimeouts();
  await flush();
  assert.deepEqual(servicesGets(), [], "a hidden panel fetches nothing");
  // A viewer's snapshot has no details: an event is all there is.
  panels.push({ podId: "p3", dataset: {}, innerHTML: "", querySelectorAll: () => [] });
  run("handlePodServicesEvent")(stateEvent("p3", "running"));
  run("handlePodServicesEvent")(stateEvent("p3", "failed"));
  runTimeouts();
  await flush();
  assert.deepEqual(servicesGets(), [], "a viewer fetches nothing");

  // ---- A view's title is the file's, so anyone who can write the file
  // chooses it, and every member sees it: it is text in the title bar and on
  // the state page, never markup.
  const evil = '<img src=x onerror="globalThis.pwned=1">';
  run("setPodServicesSnapshot")("p3", { pod_id: "p3", container_running: true, config_known: true,
    services: [{ name: "web", state: "running" }], views: [{ name: "x", title: evil, mode: "iframe", service: "web" }] });
  const X = run("createToolTileLeaf")("webview", "p3", { view: "x" });
  sb.state.tileRoot = X;
  mounted.clear();
  const hX = mountTile(X);
  sb.renderMain();
  await flush();
  const headX = run("renderWebviewTileHeadHTML")(X, pods[2], "seen");
  assert.ok(!headX.includes("<img") && headX.includes("&lt;img src=x onerror=&quot;"), "the title bar shows the title as text: " + headX);
  assert.equal(page(hX), "not-owner");
  assert.ok(!hX._html.includes("<img") && hX._html.includes("&lt;img src=x"), "the state page shows it as text: " + hX._html);
  assert.ok(hX._html.includes("<code>web</code> is running"), "a member is told the view's service runs: " + hX._html);
  // A view with no service (a port only): nothing is said of a service.
  run("setPodServicesSnapshot")("p3", { pod_id: "p3", container_running: true, config_known: true, services: [], views: [{ name: "x", title: "X", mode: "iframe" }] });
  sb.renderMain();
  await flush();
  assert.equal(page(hX), "not-owner");
  assert.ok(!/service/i.test(hX._html.replace(/data-[a-z-]+="[^"]*"/g, "")) && hX._html.includes("The Pod is running"), "a port-only view names no service: " + hX._html);

  // ---- Start is sent once however often it is pressed while it runs.
  servicesBody = full();
  run("setPodServicesSnapshot")("p1", full());
  const D2 = run("createToolTileLeaf")("webview", "p1", { view: "docs" });
  const W2 = run("createToolTileLeaf")("webview", "p1", { view: "site" });
  sb.state.tileRoot = { type: "split", id: "s7", dir: "horizontal", ratio: 0.5, a: D2, b: W2 };
  mounted.clear();
  const hD2 = mountTile(D2);
  mountTile(W2);
  sb.renderMain();
  await flush();
  assert.equal(page(hD2), "service-down");
  apiCalls.length = 0;
  const presses = [run("runWebviewTileAction")(D2.id), run("runWebviewTileAction")(D2.id), run("runWebviewTileAction")(D2.id)];
  assert.equal(page(hD2), "busy", "the tile says it is starting");
  await Promise.all(presses);
  await flush();
  assert.deepEqual(apiCalls.filter((u) => u.endsWith("/start POST")), ["/api/pods/p1/services/api/start POST"], "one start: " + apiCalls.join(" | "));

  // ---- ↗ opens the view in a tab that cannot reach this page (no opener).
  const tabs = [];
  sb.window.open = () => { const t = { opener: sb.window, closed: false, url: "", location: { replace(u) { t.url = u; } }, close() { t.closed = true; } }; tabs.push(t); return t; };
  await run("openWebviewTab")(W2.id);
  assert.equal(tabs.length, 1);
  assert.equal(tabs[0].opener, null, "the tab has no opener");
  assert.ok(tabs[0].url.startsWith("https://x.preview.test/enter?") && tabs[0].url.endsWith("&8000/"), "it opens the view's own page: " + tabs[0].url);

  // ---- Restore lays the group out from the anchor tile's size on screen:
  // beside a wide, short chat (1600 x 400) three views make a grid of two
  // columns; below a tall one (500 x 900) the group goes under it.
  const restoreAt = (w, h) => {
    sb.state.tileRoot = { type: "leaf", id: "c1", botId: "bot1", podId: "p1" };
    sb.state.focusedTileId = "c1";
    sb.state.focusedToolTileId = "";
    mounted.clear();
    anchorEls.set("c1", { getBoundingClientRect: () => ({ width: w, height: h }) });
    run("restorePodViews")("p1");
    return sb.state.tileRoot;
  };
  const wideAnchor = restoreAt(1600, 400);
  assert.equal(wideAnchor.dir, "horizontal", "beside the wide anchor");
  assert.equal(wideAnchor.b.dir, "vertical", "rows");
  assert.equal(wideAnchor.b.a.dir, "horizontal", "the first of two columns: " + JSON.stringify(wideAnchor.b));
  const tallAnchor = restoreAt(500, 900);
  assert.equal(tallAnchor.dir, "vertical", "below the tall anchor");
  // No anchor on screen: the grid's own box (1152 x 848, the sidebar open).
  anchorEls.clear();
  sb.state.tileRoot = { type: "leaf", id: "c1", botId: "bot1", podId: "p1" };
  run("restorePodViews")("p1");
  assert.equal(sb.state.tileRoot.dir, "horizontal");
  // An anchor not on screen (a tool tucked away) counts at its size with every
  // tile side by side: Files, right of a chat at 0.5, is 573 x 848 (the grid
  // 1152 x 848), taller than wide, so the group goes below it, sized from it.
  sb.state.tileRoot = { type: "split", id: "hs", dir: "horizontal", ratio: 0.5, a: { type: "leaf", id: "c1", botId: "bot1", podId: "p1" }, b: { type: "leaf", id: "f1", kind: "files", podId: "p1" } };
  sb.state.focusedTileId = "c1";
  sb.state.focusedToolTileId = "f1";
  mounted.clear();
  anchorEls.clear();
  run("restorePodViews")("p1");
  const besideFiles = sb.state.tileRoot.b;
  assert.equal(besideFiles.dir, "vertical", "below the tucked Files: " + JSON.stringify(sb.state.tileRoot));
  assert.equal(besideFiles.a.id, "f1");
  assert.equal(besideFiles.b.dir, "vertical", "rows in its 573 x 421 share: " + JSON.stringify(besideFiles.b));
  assert.equal(besideFiles.b.a.dir, "horizontal", "of two columns (one column would leave 136 px each)");
  // An empty workspace: the three views fill the grid's own box, the window
  // less the left sidebar. At 1440 x 700 (a 648 px grid) with the sidebar
  // open (1152 px) that is two columns (rows of 2 and 1); with it closed
  // (1440 px), one row of three.
  const restoreEmpty = (collapsed) => {
    sb.sidebarCollapsed = () => collapsed;
    sb.tileGridHeightPx = () => 648;
    sb.state.tileRoot = null;
    sb.state.focusedTileId = "";
    sb.state.focusedToolTileId = "";
    run("restorePodViews")("p1");
    const root = sb.state.tileRoot;
    sb.sidebarCollapsed = () => false;
    sb.tileGridHeightPx = () => 848;
    return root;
  };
  const open2 = restoreEmpty(false);
  assert.equal(open2.dir, "vertical", "two rows: " + JSON.stringify(open2));
  assert.equal(open2.a.dir, "horizontal", "the first of two columns");
  assert.equal(run("collectTileLeaves")(open2).length, 3);
  const closed3 = restoreEmpty(true);
  assert.equal(closed3.dir, "horizontal", "one row: " + JSON.stringify(closed3));
  assert.ok(closed3.a.dir !== "vertical" && closed3.b.dir !== "vertical", "no stacked row");
  console.log("ok");
})().catch((e) => { console.error(e); process.exit(1); });
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Webview tiles VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}

// The workspaces' document is stored as version 2 while any of its trees has a
// Webview tile (a build before Webview tiles would drop them and write the
// rest back; it only reads a version it does not know), and as version 1
// again once none is left. Tabs of this build read and write either; closing
// a workspace with Webview tiles asks the server nothing.
func TestTileWorkspacesWebviewVersionVM(t *testing.T) {
	runTileWorkspacesVM(t, "webview version", `
fresh();
const WV = (id, view) => ({ type: "leaf", id, kind: "webview", podId: "pod-1", view });
const dotsSpy = (sb) => { sb.syncPodViewDots = () => sb.calls.push("dots"); };
const dots = (sb) => sb.calls.filter((c) => c === "dots").length;
const A = tab("A", { selectedBotId: "bot-a", before: dotsSpy });
grid(A, S("s1", "horizontal", L("c1", "bot-a"), WV("wv1", "site")));
assert.equal(A.run("persistTileLayout()"), true);
assert.equal(doc().v, 2, "stored as version 2 with a Webview tile");
assert.equal(treeOf("ws1"), "h(chat:bot-a,webview@pod-1)");
assert.equal(doc().workspaces[0].tileRoot.b.view, "site");
// Another tab of this build reads it and may write it.
const B = tab("B", { selectedBotId: "bot-a", before: dotsSpy });
assert.equal(shape(B.state.tileRoot), "h(chat:bot-a,webview@pod-1)");
assert.equal(B.run("persistTileLayout()"), true, "not read-only");
assert.equal(B.calls.filter((c) => c.startsWith("toast:")).length, 0);
assert.equal(doc().v, 2);
// A second workspace; the dot's other trees are the workspaces not shown.
A.run("addTileWorkspaceTab()");
grid(A, S("s2", "vertical", L("c2", "bot-b"), WV("wv2", "docs")));
A.run("persistTileLayout()");
assert.deepEqual([...A.run("otherTileWorkspaceRoots()")].map(shape), ["h(chat:bot-a,webview@pod-1)"]);
grid(A, L("c2", "bot-b"));
A.run("persistTileLayout()");
assert.equal(doc().v, 2, "the hidden workspace still has one");
// Another tab's save: B's dots follow the workspaces it hears of.
const bDots = dots(B);
hear(B);
assert.equal(dots(B), bDots + 1, "another tab's save repaints the views dots");
A.apiCalls.length = 0;
A.confirmAnswer = true;
const aDots = dots(A);
A.run("closeTileWorkspaceTab")("ws1");
assert.equal(dots(A), aDots + 1, "closing a workspace repaints the views dots (a view open only there gets its dot back)");
assert.equal(doc().workspaces.length, 1);
assert.equal(doc().v, 1, "no Webview tile left: version 1 again");
assert.deepEqual(A.apiCalls, [], "closing a workspace with a Webview tile asks the server nothing");
assert.deepEqual([...A.run("otherTileWorkspaceRoots()")], []);
`)
}
