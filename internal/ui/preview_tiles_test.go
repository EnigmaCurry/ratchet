package ui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Preview tiles, run in a VM with the real app.js code (section 9c and the
// Preview tiles section): a tile pinned to one Pod talks only to that Pod's
// endpoints while another is selected; a Pod has one Preview tile, and opening
// Preview for it again focuses that tile; a following tile hands a Pod's
// preview over to a pinned tile (Live Chrome joins the running page) and takes
// it back with "Show here", never both live at once; closing or hiding a tile stops its
// keepalive, socket and stage observer; a lock tears down every view of the
// Pod; show_preview goes to the tile showing the Pod.
func TestPreviewTilesVM(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/app.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js: status = %d", rec.Code)
	}
	appJS := rec.Body.String()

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
		`else if (kind === "preview" && isAnyPodPreviewEnabled()) openPreviewTileForPod(podId);`,
		"if (previewView) disposePreviewTile(previewView);",
		"  syncFilesTiles();\n  syncPreviewTiles();",
		"reconcilePreviewTileEl(tileEl, leaf, pod);",
		"teardownPodPreviewsForLock(podId);\n  disposePodTerminals(podId",
	} {
		if !strings.Contains(appJS, want) {
			t.Errorf("app.js is missing %q", want)
		}
	}
	if disp := slice("function disposeMountedTileEl(tileId)", "function disposeAllMountedTileEls("); !strings.Contains(disp, "disposePreviewTile(") {
		t.Error("disposeMountedTileEl must dispose a Preview tile's controller")
	}

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the Preview tiles VM test")
	}
	code := strings.Join([]string{
		tilesScriptForVM(t),
		slice("// The Pod a tool leaf shows now", "// Responsive layout mode sync."),
		slice("// 9c. Pod Preview", "function observeTerminalResize(ctrl)"),
		slice("// ---- Preview tiles ----", "// The Preview tiles of visibleLeaves"),
		slice("// ---- Where a bot's show_file / show_preview lands", "// ---------------------------------------------------------------------------\n// Workspace drag-out"),
	}, "\n")

	prelude := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const pods = [{ id: "p1", slug: "web" }, { id: "p2", slug: "infra" }];
const locked = new Set();
const apiCalls = [];
const intervals = new Map();
let nextId = 1;
const sockets = [];
const observers = [];
const calls = { placed: [], focus: 0, renders: 0, unlock: 0, revealed: [], narrowShown: [] };
const held = [];
class FakeWS {
  constructor(url) { this.url = url; this.readyState = 1; this.sent = []; this.closed = false; sockets.push(this); }
  send(m) { this.sent.push(JSON.parse(m)); }
  close() { this.readyState = 3; this.closed = true; }
}
FakeWS.OPEN = 1;
class FakeRO {
  constructor(cb) { this.cb = cb; this.disconnected = false; observers.push(this); }
  observe(el) { this.el = el; }
  disconnect() { this.disconnected = true; }
}
const storage = new Map([
  ["ratchet.podPreview.p1", JSON.stringify({ port: 3000, path: "/app" })],
  ["ratchet.podPreview.p2", JSON.stringify({ port: 4000, path: "/" })],
]);
// A Preview host: what ensurePodPreviewDOM builds, as the code queries it.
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
  const h = {
    dataset: { previewView: viewId }, hidden: false, isConnected: true, _html: "", built: false, frame,
    get innerHTML() { return this._html; },
    set innerHTML(v) { this._html = v; this.built = v.includes("pod-preview-frame"); if (this.built) frame._src = ""; },
    querySelector(sel) {
      if (sel === ".pod-preview-elsewhere") return this._html.includes("pod-preview-elsewhere") ? {} : null;
      return this.built ? parts[sel] || null : null;
    },
  };
  return h;
}
// Tiles in the page, as renderMain reconciles them: id -> { leaf, el, host }.
const mounted = new Map();
const sb = {
  state: { pods, tileRoot: null, focusedTileId: "", focusedToolTileId: "", podPreviewEnabled: true, podPreviewCdpEnabled: true },
  selectedPodId: "p1",
  selectedPod: () => pods.find((p) => p.id === sb.selectedPodId) || null,
  isPodLocked: (p) => Boolean(p && locked.has(p.id)),
  tileFollowPodId: () => sb.selectedPodId,
  esc: (s) => String(s ?? "").replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;"),
  escAttr: (s) => String(s ?? "").replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;"),
  narrow: false,
  hold: false,
  storageGet: (k) => storage.get(k) || null,
  storageSet: (k, v) => storage.set(k, v),
  toast() {},
  setInterval: (fn) => { const id = nextId++; intervals.set(id, fn); return id; },
  clearInterval: (id) => intervals.delete(id),
  setTimeout: () => 0, clearTimeout() {},
  fetch: async () => ({ ok: true }),
  api: (url, opts) => {
    apiCalls.push(url + (opts && opts.method ? " " + opts.method : ""));
    if (url.endsWith("/preview")) return Promise.resolve({ enabled: true, origin_template: "https://{port}.preview.test" });
    if (url.endsWith("/preview/sessions") && sb.hold) return new Promise((r) => held.push(() => r({ origin: "https://x.preview.test", url: "https://x.preview.test/enter?" + url.split("/")[3] })));
    if (url.endsWith("/preview/sessions")) return Promise.resolve({ origin: "https://x.preview.test", url: "https://x.preview.test/enter?" + url.split("/")[3] });
    if (url.endsWith("/preview/bookmarks")) return Promise.resolve({ bookmarks: [{ id: "b1", name: "n", port: 3000, path: "/" }] });
    return Promise.resolve({});
  },
  WebSocket: FakeWS,
  ResizeObserver: FakeRO,
  window: { location: { protocol: "https:", host: "app.test" }, devicePixelRatio: 1, listeners: {}, addEventListener(t, fn) { (this.listeners[t] ||= []).push(fn); } },
  document: {
    activeElement: null,
    listeners: {},
    addEventListener(t, fn) { (this.listeners[t] ||= []).push(fn); },
    body: { classes: new Set(), classList: { toggle(c, on) { on ? sb.document.body.classes.add(c) : sb.document.body.classes.delete(c); }, contains: (c) => sb.document.body.classes.has(c) } },
  },
  computeChatTilingCollapsed: () => sb.narrow,
  // Every tile in the tree is on screen (a wide grid) unless its host left the page.
  getVisibleTileLeaves: () => run("collectTileLeaves")(sb.state.tileRoot).filter((l) => !mounted.has(l.id) || mounted.get(l.id).host.isConnected),
  placeToolTileBeside: (anchor, kind, podId) => { calls.placed.push(kind + ":" + podId); return "N"; },
  syncTileFocusClasses() { calls.focus++; },
  focusToolTile() {},
  revealToolTile(id) { calls.revealed.push(id); },
  showNarrowTile(id) { calls.narrowShown.push(id); },
  openUnlockPodModal() { calls.unlock++; },
  isDemoMode: () => false,
  // What renderMain does for Preview: reconcile the tiles in the page, then
  // syncWorkspacePane's syncPreviewTiles.
  renderMain() {
    calls.renders++;
    const inTree = new Set(run("collectTileLeaves")(sb.state.tileRoot).map((l) => l.id));
    for (const m of mounted.values()) {
      if (m.host.isConnected && inTree.has(m.leaf.id)) run("reconcilePreviewTileEl")(m.el, m.leaf, pods.find((p) => p.id === run("toolTilePodId")(m.leaf)) || null);
    }
    run("syncPreviewTiles")();
  },
};
vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
const run = (src) => vm.runInContext(src, sb);
const flush = async () => { for (let i = 0; i < 8; i++) await new Promise((r) => setImmediate(r)); };
const side = () => ctrl("S");
const ctrl = (id) => run("podPreviewCtrls").get(id);
const tileLeaf = (id, podId, follow) => (follow ? { type: "leaf", id, kind: "preview", podId, follow: true } : { type: "leaf", id, kind: "preview", podId });
const split = (a, b) => ({ type: "split", id: "s" + a.id + b.id, dir: "horizontal", ratio: 0.5, a, b });
const chat = { type: "leaf", id: "c1", botId: "bot1", podId: "p1" };
// Mounts a tile's host, as reconcileToolTileEl does.
function mountTile(leaf) {
  const host = mkHost(leaf.id);
  const el = { querySelector: (s) => (s === ".preview-tile-host" ? host : null) };
  mounted.set(leaf.id, { leaf, el, host });
  run("reconcilePreviewTileEl")(el, leaf, pods.find((p) => p.id === run("toolTilePodId")(leaf)) || null);
  return host;
}
// S: a Preview tile following the focused chat's Pod (the selected Pod here).
const S = tileLeaf("S", "p1", true);
const liveIntervals = () => intervals.size;
const openSockets = () => sockets.filter((s) => !s.closed);
`
	body1 := `
(async () => {
  // ---- A following tile S shows p1 (the selected Pod) in Live Chrome.
  sb.state.tileRoot = split(chat, S);
  const sideHost = mountTile(S);
  side().mode = "cdp";
  side().modeExplicit = true;
  sb.renderMain();
  await flush();
  assert.equal(side().podId, "p1");
  assert.equal(openSockets().length, 1, "the following tile's socket");
  assert.ok(openSockets()[0].url.includes("/api/pods/p1/preview/cdp?port=3000"), openSockets()[0].url);

  // ---- One tile per Pod: opening Preview for p1 focuses the tile showing it.
  run("openPreviewTileForPod")("p1");
  assert.deepEqual(calls.placed, [], "no second tile for p1");
  assert.equal(sb.state.focusedToolTileId, "S", "the tile showing p1 takes the focus");
  // With no tile showing p2, a new one is placed beside the chat.
  run("openPreviewTileForPod")("p2");
  assert.deepEqual(calls.placed, ["preview:p2"], "a new tile is placed");
  calls.placed.length = 0;

  // ---- A tile A pinned to p1 is picked ("Show here"): S hands p1 over.
  const A = tileLeaf("A", "p1");
  sb.state.tileRoot = split(split(chat, S), A);
  const hostA = mountTile(A);
  run("showPodPreviewHere")("A", "p1");
  await flush();
  const pvA = ctrl("A");
  assert.equal(pvA.podId, "p1", "the tile shows p1");
  assert.equal(pvA.mode, "cdp", "the tile carries on in the other tile's mode");
  assert.equal(side().podId, "", "S let go of p1");
  assert.equal(sideHost.dataset.elsewhere, "A");
  assert.ok(sideHost.innerHTML.includes("pod-preview-show-here"), "S offers Show here");
  assert.equal(openSockets().length, 1, "never two live views of one Pod");
  const tileSock = openSockets()[0];
  assert.ok(tileSock.url.includes("/api/pods/p1/preview/cdp") && !tileSock.url.includes("port="), "the tile joins the running page: " + tileSock.url);

  // Opening Preview for p1 again focuses the tile showing it, not the first in the tree.
  sb.state.focusedToolTileId = "";
  run("openPreviewTileForPod")("p1");
  assert.deepEqual(calls.placed, [], "no second tile for p1");
  assert.equal(sb.state.focusedToolTileId, "A", "the Pod's showing tile takes the focus");

  // ---- "Show here" in S takes it back; A shows the card.
  run("showPodPreviewHere")("S", "p1");
  await flush();
  assert.equal(side().podId, "p1");
  assert.equal(pvA.podId, "", "the tile let go of p1");
  assert.equal(hostA.dataset.elsewhere, "S");
  assert.equal(openSockets().length, 1, "one live view");
  assert.ok(!openSockets()[0].url.includes("port="), "S joins the running page too");
  // Opening Preview for p1 now focuses S, which shows it, not the pinned tile.
  sb.state.focusedToolTileId = "";
  run("openPreviewTileForPod")("p1");
  assert.equal(sb.state.focusedToolTileId, "S", "the tile showing the Pod wins over one pinned to it");
  assert.deepEqual(calls.placed, []);
  // And A takes it again.
  run("showPodPreviewHere")("A", "p1");
  await flush();
  assert.equal(pvA.podId, "p1");
  assert.equal(side().podId, "");
  assert.equal(openSockets().length, 1);

  // ---- Pod targeting: a second tile P2 on p2 talks only to p2, while A stays on p1 and talks only to p1.
  const P2 = tileLeaf("P2", "p2");
  sb.state.tileRoot = split(split(chat, P2), A);
  const hostP2 = mountTile(P2);
  ctrl("P2").mode = "iframe";
  ctrl("P2").modeExplicit = true;
  sb.selectedPodId = "p2";
  sb.renderMain();
  await flush();
  assert.equal(ctrl("P2").podId, "p2", "p2's tile shows p2");
  assert.equal(pvA.podId, "p1", "p1's tile stays fixed on p1 when selected Pod changes");
  const tileSockNow = openSockets().find((s) => s.url.includes("/p1/"));
  assert.ok(tileSockNow, "the tile's socket is p1's");
  // A toolbar button inside a tile acts on that tile's controller.
  const inTile = { closest: (s) => (s === "[data-preview-view]" ? hostA : null) };
  assert.equal(run("podPreviewCtrlForEl")(inTile), pvA, "an element in the tile finds the tile's controller");
  assert.equal(run("podPreviewCtrlForEl")({ closest: (s) => (s === "[data-preview-view]" ? hostP2 : null) }), ctrl("P2"));
  assert.equal(run("podPreviewCtrlForEl")({ closest: () => null }), null, "outside a Preview tile: no controller");
  pvA.status = "live";
  hostA.querySelector("form.pod-preview-bar").elements.port.value = "3000";
  hostA.querySelector("form.pod-preview-bar").elements.path.value = pvA.path;
  run("reloadPodPreview")(run("podPreviewCtrlForEl")(inTile));
  assert.deepEqual(tileSockNow.sent.map((m) => m.type).slice(-1), ["reload"], "reload goes to p1's socket");
  assert.ok(openSockets().every((s) => s === tileSockNow || !s.sent.some((m) => m.type === "reload")), "nothing else was reloaded");
  // P2 (iframe on p2) asked only p2's endpoints; nothing of A's went to p2.
  assert.ok(apiCalls.some((u) => u.startsWith("/api/pods/p2/preview/sessions")), apiCalls.join(" | "));
  assert.ok(sockets.every((s) => !s.url.includes("/p2/")), "no socket to p2 from the p1 tile");
  // P2's keepalive (iframe) is p2's.
  const before = apiCalls.length;
  for (const fn of intervals.values()) fn();
  await flush();
  assert.deepEqual(apiCalls.slice(before), ["/api/pods/p2/preview/keepalive POST"], "only p2's keepalive runs (the p1 tile is in Live Chrome)");
  run("disposePreviewTile")("P2");
  mounted.delete("P2");
  sb.state.tileRoot = split(split(chat, S), A);

  // ---- show_preview for p1 goes to the tile showing p1; no tile is added.
  sb.selectedPodId = "p1";
  sb.renderMain();
  await flush();
  assert.equal(sideHost.dataset.elsewhere, "A", "back on p1, S shows the card");
  run("handleShowPreviewEvent")({ pod_id: "p1", payload: { port: 3000, path: "/app", mode: "cdp" } });
  await flush();
  assert.deepEqual(calls.placed, [], "no tile is added for a Pod shown in a tile");
  assert.ok(openSockets().every((s) => s.url.includes("/p1/")) && openSockets().length === 1, "p1's one socket: " + openSockets().map((s) => s.url).join(" "));
  assert.equal(pvA.podId, "p1");

  // ---- Lock: every view of p1 tears down; the tile stays with the lock screen.
  pvA.mode = "iframe";
  pvA.modeExplicit = true;
  run("closePodPreviewCdpWs")(pvA);
  run("loadPodPreview")(pvA, "p1", 3000, "/app");
  await flush();
  assert.ok(hostA.frame.src.includes("p1"), "the tile's frame shows p1: " + hostA.frame.src);
  assert.ok([...intervals.keys()].includes(pvA.keepaliveTimer), "the tile's keepalive runs");
  pvA.bookmarks = [{ id: "b1", name: "secret", port: 3000, path: "/" }];
  locked.add("p1");
  run("teardownPodPreviewsForLock")("p1");
  assert.equal(pvA.status, "locked", "the tile shows the lock screen");
  assert.equal(pvA.keepaliveTimer, null, "the tile's keepalive stopped");
  assert.ok(![...intervals.keys()].some((id) => id === pvA.keepaliveTimer), "no keepalive left for p1's tile");
  assert.equal(hostA.frame.src, "about:blank", "the tile's frame is blank");
  assert.equal(pvA.bookmarks, null, "the tile's bookmarks are wiped");
  assert.equal(pvA.cdpWs, null);
  locked.delete("p1");

  // ---- A hidden tile (narrow window) stops; disposing a tile stops everything.
  run("loadPodPreview")(pvA, "p1", 3000, "/app");
  await flush();
  assert.ok(pvA.keepaliveTimer, "live again");
  hostA.isConnected = false;
  sb.renderMain();
  await flush();
  assert.equal(pvA.keepaliveTimer, null, "a hidden tile's keepalive stops");
  assert.equal(pvA.podId, "", "a hidden tile lets go of its Pod");
  assert.equal(side().podId, "p1", "the other tile of p1 shows it meanwhile");
  hostA.isConnected = true;
  sb.renderMain();
  await flush();
  assert.equal(pvA.podId, "p1", "shown again, the picked tile takes it back");
  // With every tile of p1 hidden, the hidden tile still stops.
  sideHost.isConnected = false;
  hostA.isConnected = false;
  sb.renderMain();
  await flush();
  assert.equal(pvA.keepaliveTimer, null, "a hidden tile's keepalive stops with no tile to take over");
  assert.ok(!pvA.cdpWs, "and it has no socket");
  assert.equal(side().podId, "", "the hidden S holds nothing either");
  hostA.isConnected = true;
  sideHost.isConnected = true;
  sb.renderMain();
  await flush();
  assert.equal(pvA.podId, "p1");
  pvA.mode = "cdp";
  run("loadPodPreview")(pvA, "p1", 3000, "/app");
  await flush();
  const sockA = pvA.cdpWs;
  assert.ok(sockA && !sockA.closed);
  const roA = pvA.stageResizeObserver;
  assert.ok(roA && !roA.disconnected, "the tile observes its stage");
  run("disposePreviewTile")("A");
  mounted.delete("A");
  assert.ok(sockA.closed, "closing the tile closes its socket");
  assert.equal(pvA.keepaliveTimer, null);
  assert.ok(roA.disconnected, "and its stage observer");
  assert.equal(ctrl("A"), undefined, "its controller is gone");
  assert.equal(run("podPreviewClaims").get("p1"), undefined, "and its claim");
  sb.state.tileRoot = split(chat, S);
  sb.renderMain();
  await flush();
  assert.equal(side().podId, "p1", "the remaining tile shows the Pod again");
  assert.equal(sideHost.dataset.elsewhere, undefined);

  // ---- A tile never follows when selectedPodId changes; replacing it with a p2 tile hands off cleanly.
  const F = tileLeaf("F", "p1");
  sb.state.tileRoot = split(chat, F);
  const hostF = mountTile(F);
  sb.renderMain();
  await flush();
  assert.equal(side().podId, "", "S left the grid and let go");
  const pvF = ctrl("F");
  assert.equal(pvF.podId, "p1");
  pvF.mode = "cdp";
  pvF.modeExplicit = true;
  sb.selectedPodId = "p2";
  sb.renderMain();
  await flush();
  assert.equal(pvF.podId, "p1", "tile stays bound to p1 even when selectedPodId changes");
  assert.equal(hostF.dataset.previewView, "F");
  console.log("ok");
})().catch((e) => { console.error(e); process.exit(1); });
`
	body2 := `
(async () => {
  const navs = (s) => s.sent.filter((m) => m.type === "navigate");
  const status = (s, msg) => s.onmessage({ data: JSON.stringify(Object.assign({ type: "status" }, msg)) });
  const post = (source, origin, code) => sb.window.listeners.message.forEach((fn) => fn({ source, origin, data: { source: "ratchet-preview", code } }));

  // ---- A following tile S shows p1 in Live Chrome; a tile T pinned to p1 takes it over.
  sb.state.tileRoot = split(chat, S);
  const sideHost = mountTile(S);
  side().mode = "cdp";
  side().modeExplicit = true;
  sb.renderMain();
  await flush();
  const T = tileLeaf("T", "p1");
  sb.state.tileRoot = split(split(chat, S), T);
  const hostT = mountTile(T);
  run("showPodPreviewHere")("T", "p1");
  await flush();
  const pvT = ctrl("T");
  assert.equal(pvT.podId, "p1");
  assert.ok(!run("podPreviewHandoffs").has("p1"), "the tile used up S's hand-over");
  assert.equal(pvT.handoffAttach, false, "the attach flag is reset once used");
  const attachSock = pvT.cdpWs;
  assert.ok(attachSock && !attachSock.url.includes("port="), "a fresh hand-over attaches: " + attachSock.url);

  // ---- The attach finds no page (the server's grace ended): navigate to the saved port and path, once.
  status(attachSock, { status: "stopped" });
  assert.deepEqual(navs(attachSock), [{ type: "navigate", port: 3000, path: "/app" }], "the view loads what the last one showed");
  assert.equal(pvT.status, "loading");
  assert.equal(pvT.cdpStoppedByServer, false);
  status(attachSock, { status: "live", port: 3000, path: "/app" });
  assert.equal(pvT.status, "live");
  status(attachSock, { status: "stopped" });
  assert.equal(navs(attachSock).length, 1, "a later stop is the server's own: no second navigate");
  assert.equal(pvT.cdpStoppedByServer, true);
  // An attach that finds the page running does not navigate later on a stop.
  run("closePodPreviewCdpWs")(pvT);
  pvT.status = "idle";
  pvT.cdpStoppedByServer = false;
  run("connectPodPreviewCdp")(pvT, "p1", 3000, "/app", { attachExisting: true, syncViewport: true, navigateIfStopped: true });
  const s2 = pvT.cdpWs;
  status(s2, { status: "live", port: 3000, path: "/app" });
  status(s2, { status: "stopped" });
  assert.equal(navs(s2).length, 0, "only the first status after the attach decides");
  // A stop with an error is not navigated.
  run("closePodPreviewCdpWs")(pvT);
  run("connectPodPreviewCdp")(pvT, "p1", 3000, "/app", { attachExisting: true, syncViewport: true, navigateIfStopped: true });
  const s3 = pvT.cdpWs;
  status(s3, { status: "stopped", error: "pod is asleep", code: "pod_asleep" });
  assert.equal(navs(s3).length, 0);
  // show_preview's own attach (no hand-over) keeps today's behaviour.
  run("closePodPreviewCdpWs")(pvT);
  run("connectPodPreviewCdp")(pvT, "p1", 3000, "/app", { attachExisting: true });
  const s4 = pvT.cdpWs;
  status(s4, { status: "stopped" });
  assert.equal(navs(s4).length, 0, "a plain attach does not navigate");

  // ---- A hand-over older than the server's grace loads the port as usual.
  run("closePodPreviewCdpWs")(pvT);
  pvT.status = "live";
  sideHost.isConnected = false;
  hostT.isConnected = false;
  sb.renderMain();
  await flush();
  assert.equal(pvT.podId, "", "the hidden tile let go");
  const h = run("podPreviewHandoffs").get("p1");
  assert.equal(h.mode, "cdp");
  h.at -= 49000;
  hostT.isConnected = true;
  sb.renderMain();
  await flush();
  assert.ok(!pvT.cdpWs.url.includes("port="), "within the grace it still attaches: " + pvT.cdpWs.url);
  hostT.isConnected = false;
  sb.renderMain();
  await flush();
  run("podPreviewHandoffs").get("p1").at -= 51000;
  hostT.isConnected = true;
  sb.renderMain();
  await flush();
  assert.ok(pvT.cdpWs.url.includes("port=3000") && pvT.cdpWs.url.includes("path=%2Fapp"), "after it, it navigates: " + pvT.cdpWs.url);
  assert.equal(pvT.cdpAttachFallback, null, "and needs no fallback");
  sideHost.isConnected = true;

  // ---- The resize listener serves every tile.
  pvT.viewportMode = "responsive";
  hostT.querySelector(".pod-preview-stage").clientWidth = 640;
  sb.window.listeners.resize.forEach((fn) => fn());
  assert.equal(pvT.stageWidth, 640, "a window resize lays out the tile's stage");

  // ---- postMessage goes to the view whose frame sent it, from its own origin only.
  const S2 = tileLeaf("S2", "p2");
  sb.state.tileRoot = split(split(chat, S2), T);
  const side2Host = mountTile(S2);
  const pvS2 = ctrl("S2");
  pvS2.mode = "iframe";
  pvS2.modeExplicit = true;
  sb.renderMain();
  await flush();
  pvT.mode = "iframe";
  pvT.modeExplicit = true;
  run("loadPodPreview")(pvT, "p1", 3000, "/app");
  await flush();
  assert.equal(pvS2.status, "live");
  assert.equal(pvT.status, "live");
  assert.ok(hostT.innerHTML.includes('sandbox="allow-scripts allow-same-origin allow-forms allow-modals allow-popups allow-downloads" referrerpolicy="no-referrer" allow=""'), "the frame is sandboxed");
  assert.ok(!/allow-top-navigation|allow-popups-to-escape/.test(hostT.innerHTML), "and may not navigate the app");
  post(side2Host.frame.contentWindow, pvS2.origin, "pod_asleep");
  assert.equal(pvS2.status, "asleep", "S2's frame reaches S2");
  assert.equal(pvT.status, "live", "and not the tile");
  post(hostT.frame.contentWindow, "https://evil.test", "pod_locked");
  assert.equal(pvT.status, "live", "another origin is ignored");
  post({}, pvT.origin, "pod_locked");
  assert.equal(pvT.status, "live", "an unknown frame is ignored");
  post(hostT.frame.contentWindow, pvT.origin, "pod_locked");
  assert.equal(pvT.status, "locked", "the tile's frame reaches the tile");
  assert.equal(pvS2.status, "asleep");

  // ---- A late ticket after the view let go of its Pod is dropped.
  sb.hold = true;
  run("loadPodPreview")(pvS2, "p2", 4000, "/");
  await flush();
  assert.equal(held.length, 1, "the ticket is pending");
  run("releasePodPreviewView")(pvS2);
  held.shift()();
  await flush();
  sb.hold = false;
  assert.equal(side2Host.frame.src, "about:blank", "the late ticket is not loaded");
  assert.equal(pvS2.keepaliveTimer, null, "and starts no keepalive");
  run("disposePreviewTile")("S2");
  mounted.delete("S2");
  sb.state.tileRoot = split(split(chat, S), T);

  // ---- "Show here" in S; the card drops T's form handlers.
  run("loadPodPreview")(pvT, "p1", 3000, "/app");
  await flush();
  hostT.onsubmit = () => {};
  hostT.onkeydown = () => {};
  sb.selectedPodId = "p1";
  sb.renderMain();
  run("showPodPreviewHere")("S", "p1");
  await flush();
  assert.equal(side().podId, "p1");
  assert.equal(hostT.dataset.elsewhere, "S");
  assert.equal(hostT.onsubmit, null, "the card drops the toolbar's handlers");
  assert.equal(hostT.onkeydown, null);
  // With S out of the page, T shows p1 even under S's claim.
  sideHost.isConnected = false;
  assert.equal(run("podPreviewOwnerView")("p1"), "T", "a tile out of the page does not hold the Pod");
  sideHost.isConnected = true;
  assert.equal(run("podPreviewOwnerView")("p1"), "S");
  // "Show here" in T hands p1 back to T, and S shows the elsewhere card.
  run("showPodPreviewHere")("T", "p1");
  await flush();
  assert.equal(pvT.podId, "p1", "p1 is back in T");
  assert.equal(sideHost.dataset.elsewhere, "T");

  // ---- The card escapes the Pod's name and the view id.
  const cardHost = mkHost("x");
  run("renderPodPreviewElsewhere")({ viewId: 'v"><img src=x>' }, cardHost, { id: "p9", display_name: "<b>bad</b>" }, 'o"><i>');
  assert.ok(!cardHost.innerHTML.includes("<b>bad</b>") && cardHost.innerHTML.includes("&lt;b&gt;bad&lt;/b&gt;"), cardHost.innerHTML);
  assert.ok(!cardHost.innerHTML.includes('"><img') && !cardHost.innerHTML.includes('"><i>'), "view ids are escaped");

  // ---- show_preview steps go to the tile showing the Pod.
  const placedBefore = calls.placed.length;
  run("openPodPreviewStepTarget")(pods[0], { port: 3001, path: "/step", mode: "iframe" });
  await flush();
  assert.equal(calls.placed.length, placedBefore, "no tile is added");
  assert.equal(pvT.port, 3001, "the tile loads the step's port");
  assert.equal(pvT.path, "/step");
  assert.ok(hostT.frame.src.includes("p1"));
  assert.equal(side().podId, "", "S is untouched");

  // ---- Opening a tile: refused on a locked Pod; a narrow window gets it too.
  const placed = calls.placed.length;
  locked.add("p2");
  run("openPreviewTileForPod")("p2");
  assert.equal(calls.placed.length, placed, "no tile for a locked Pod");
  assert.equal(calls.unlock, 1, "it asks to unlock instead");
  locked.delete("p2");
  sb.narrow = true;
  run("openPreviewTileForPod")("p2");
  assert.equal(calls.placed.length, placed + 1, "a narrow window gets the tile too (placeToolTileBeside shows it)");
  sb.narrow = false;

  // ---- A deleted Pod: its tile lets go, and its choices are forgotten.
  pvT.mode = "cdp";
  run("loadPodPreview")(pvT, "p1", 3000, "/app");
  await flush();
  const sockT = pvT.cdpWs;
  assert.ok(sockT && !sockT.closed);
  run("podPreviewClaims").set("p1", "T");
  run("podPreviewHandoffs").set("p1", { mode: "cdp", at: Date.now() });
  const gone = pods.splice(0, 1)[0];
  const goneHost = mountTile(T);
  assert.ok(sockT.closed, "the gone Pod's tile closes its socket");
  assert.equal(pvT.podId, "");
  assert.equal(pvT.keepaliveTimer, null);
  assert.ok(goneHost.innerHTML.includes("no longer exists"));
  run("forgetPreviewOfGonePods")();
  assert.equal(run("podPreviewClaims").has("p1"), false, "its claim is forgotten");
  assert.equal(run("podPreviewHandoffs").has("p1"), false, "and its hand-over");
  pods.unshift(gone);

  // ---- A drag whose source is re-rendered mid-drag still ends.
  const src = { isConnected: true, l: {}, addEventListener(t, fn) { this.l[t] = fn; } };
  const fire = (t, e) => sb.document.listeners[t].forEach((fn) => fn(e));
  fire("dragstart", { target: src });
  assert.ok(sb.document.body.classes.has("ui-dragging"));
  src.isConnected = false;
  src.l.dragend();
  assert.ok(!sb.document.body.classes.has("ui-dragging"), "a detached source's dragend clears the drag state");
  fire("dragstart", { target: { addEventListener() {} } });
  fire("pointerdown", {});
  assert.ok(!sb.document.body.classes.has("ui-dragging"), "a later press clears what is left");

  // ---- Rebuilding the grid: the live tile moves into the new tree, then the old tree goes.
  class N {
    constructor(cls) { this.className = cls || ""; this.childNodes = []; this.parentNode = null; this.dataset = {}; this.moves = 0; this.inserts = 0; }
    _drop(c) { this.childNodes = this.childNodes.filter((x) => x !== c); }
    appendChild(c) { if (c.parentNode) c.parentNode._drop(c); c.parentNode = this; this.childNodes.push(c); return c; }
    remove() { if (this.parentNode) this.parentNode._drop(this); this.parentNode = null; }
    insertBefore(c, ref) { if (c.parentNode) c.parentNode._drop(c); c.parentNode = this; this.childNodes.splice(this.childNodes.indexOf(ref), 0, c); c.inserts++; }
    moveBefore(c, ref) { this.insertBefore(c, ref); c.inserts--; c.moves++; }
    querySelectorAll(sel) { const out = []; const walk = (n) => { for (const k of n.childNodes) { if (sel === ".chat-tile-live-slot" && k.className === "chat-tile-live-slot") out.push(k); walk(k); } }; walk(this); return out; }
  }
  sb.document.createElement = () => new N();
  const rebuild = () => {
    const main = new N("main");
    const oldRoot = main.appendChild(new N("chat-tile-root"));
    const live = oldRoot.appendChild(new N("chat-tile"));
    const tree = new N("split");
    const slot = tree.appendChild(new N("chat-tile-live-slot"));
    slot.dataset.liveSlot = "T";
    tree.appendChild(new N("chat-tile"));
    run("replaceMainTree")(main, tree, true, new Map([["T", live]]));
    assert.equal(main.childNodes.length, 2, "the banner slot and the new root only");
    assert.ok(!main.childNodes.includes(oldRoot), "the old tree is removed");
    assert.equal(live.parentNode, tree, "the live tile is in the new tree");
    assert.equal(tree.childNodes[0], live, "in its slot's place");
    assert.equal(main.querySelectorAll(".chat-tile-live-slot").length, 0, "no slot is left");
    return live;
  };
  assert.equal(rebuild().moves, 1, "moved with moveBefore");
  delete N.prototype.moveBefore;
  const reinserted = rebuild();
  assert.equal(reinserted.moves + reinserted.inserts, 1, "re-inserted without moveBefore");
  console.log("ok");
})().catch((e) => { console.error(e); process.exit(1); });
`
	for _, part := range []struct{ name, body string }{{"tiles", body1}, {"guards", body2}} {
		t.Run(part.name, func(t *testing.T) {
			cmd := exec.Command(nodeBin, "-e", prelude+part.body)
			cmd.Env = append(os.Environ(), "SEC_CODE="+code)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("Preview tiles VM test failed: %v\n%s", err, out)
			}
			if !strings.Contains(string(out), "ok") {
				t.Fatalf("unexpected output: %s", out)
			}
		})
	}
}
