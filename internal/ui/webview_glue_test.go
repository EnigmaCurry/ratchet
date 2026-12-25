package ui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The Pod services' wiring into the rest of the app, run in a VM with the
// real functions of app.js: the event stream hands pod_services events to the
// services snapshot and reads every Pod's services again after it was down
// (not at its first open); an unlock reads the Pod's services; a lock forgets
// them (an owner's snapshot has ports, paths and errors); a locked Pod's row
// shows no views dot. Every other name those functions call is a stand-in
// that does nothing (a loose VM), so only the wiring is under test.
func TestPodServicesWiringVM(t *testing.T) {
	_, slice := appJSForVM(t)
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the Pod services wiring VM test")
	}
	code := strings.Join([]string{
		"var sseEverConnected = false, sseSource = null, sseReconnectTimer = 0, sseModalGraceTimer = 0, sseReconnectAttempt = 0, sseDisconnectReason = '', sseLastActivityAt = 0;",
		slice("function connectSSE() {", "function handleSSEEvent(data) {"),
		slice("function handleSSEEvent(data) {", "function handleSSEConnected(ev) {"),
		slice("function handlePodVMStatus(ev) {", "function handleCheckpointCreated(ev) {"),
		slice("function purgeLockedPodClientState(podId) {", "function renderLockedThreadScreen("),
		slice("function renderPodSection(pod) {", "function renderSidebar() {"),
	}, "\n")
	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const calls = [];
const spy = (name, ret) => (...args) => { calls.push(name + ":" + args.map((a) => (a && typeof a === "object" ? a.pod_id || a.id || "" : String(a))).join(",")); return ret; };
const sources = [];
const base = {
  state: { pods: [{ id: "p1", slug: "one", encrypted: true, bots: [], env: {} }, { id: "p2", slug: "two", bots: [] }], tileRoot: null, podServices: new Map(),
    closedPods: new Set(), unreadCountByBot: new Map(), workspaceByPod: new Map() },
  EventSource: class { constructor(url) { this.url = url; sources.push(this); } close() {} addEventListener() {} },
  isPodLocked: (p) => Boolean(p && p.locked), // the Pod's own flag, as handlePodVMStatus sets it
  forgetPodServices: spy("forget"),
  fetchPodServices: spy("fetch", Promise.resolve()),
  refreshAllPodServices: spy("refreshAll"),
  handlePodServicesEvent: spy("event"),
  podViewsDotHTML: (pod) => '<span data-pod-views-dot="' + pod.id + '"></span>',
  esc: (s) => String(s), escAttr: (s) => String(s),
  nestedTasks: () => [], mountedTileEls: new Map(), activePodBots: () => [], podThreads: () => [],
  getPodAutoLockExpiringInfo: () => null, vmPill: () => "", podTerminalButton: () => "", selectedBot: () => null,
  $: () => null, podTop: { podId: null },
  Date, JSON, Promise, Map, Set, Array, Object, String, Boolean, Number, Math, console,
};
// Any other name is a stand-in that does nothing and returns an empty list.
const ctx = vm.createContext(new Proxy(base, {
  has: () => true,
  get: (t, k) => (k in t ? t[k] : typeof k === "string" && !(k in globalThis) ? () => [] : globalThis[k]),
  set: (t, k, v) => { t[k] = v; return true; },
}));
vm.runInContext(process.env.SEC_CODE, ctx);
const run = (s) => vm.runInContext(s, ctx);

// The stream's first open reads nothing (boot does); a reopen reads every Pod.
run("connectSSE()");
sources.at(-1).onopen();
assert.deepEqual(calls.filter((c) => c.startsWith("refreshAll")), [], "the first open reads nothing");
run("connectSSE()");
sources.at(-1).onopen();
assert.deepEqual(calls.filter((c) => c.startsWith("refreshAll")), ["refreshAll:"], "a reopen reads every Pod's services");

// A pod_services event goes to the snapshot.
calls.length = 0;
run("handleSSEEvent")(JSON.stringify({ type: "pod_services", pod_id: "p1", payload: { pod_id: "p1", services: [] } }));
assert.deepEqual(calls, ["event:p1"]);

// A lock forgets the Pod's services; the unlock reads them again.
calls.length = 0;
run("handlePodVMStatus")({ pod_id: "p1", payload: { state: "locked", locked: true } });
assert.ok(calls.includes("forget:p1"), "a lock forgets the services: " + calls.join(" | "));
assert.ok(!calls.some((c) => c.startsWith("fetch")), "and reads nothing");
calls.length = 0;
run("purgeLockedPodClientState")("p1");
assert.deepEqual(calls.filter((c) => c.startsWith("forget")), ["forget:p1"], "the purge (boot, every lock) forgets them");
calls.length = 0;
run("handlePodVMStatus")({ pod_id: "p1", payload: { state: "active", locked: false } });
assert.deepEqual(calls.filter((c) => c.startsWith("fetch")), ["fetch:p1"], "the unlock reads them");
calls.length = 0;
run("handlePodVMStatus")({ pod_id: "p1", payload: { state: "active", locked: false } });
assert.deepEqual(calls.filter((c) => c.startsWith("fetch")), [], "a status of a Pod already open reads nothing");

// The Pod's row: the views dot while open, none while locked.
assert.ok(run("renderPodSection")(base.state.pods[0]).includes('data-pod-views-dot="p1"'), "an open Pod's row has the dot");
base.state.pods[0].locked = true;
assert.ok(!run("renderPodSection")(base.state.pods[0]).includes("data-pod-views-dot"), "a locked Pod's row has none");
console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Pod services wiring VM test failed: %v\n%s", err, out)
	}
	if !strings.HasSuffix(strings.TrimSpace(string(out)), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}

// The Pod list's services_summary in the app: refreshPods hands the list to
// fetchMissingPodServices, which takes a running Pod's summary as its
// snapshot with no GET and reads the others with GET as before (an older
// server sends none); a held snapshot is not replaced. A Webview tile of the
// Pod's owner asks for the full status (ports) only while its snapshot has
// none, and not again after that read failed.
func TestPodListServicesSummaryVM(t *testing.T) {
	_, slice := appJSForVM(t)
	refresh := slice("async function refreshPods() {", "\n}\n")
	if !strings.Contains(refresh, "fetchMissingPodServices();") {
		t.Fatal("refreshPods no longer reads the Pods' services through fetchMissingPodServices")
	}
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the Pod list services summary VM test")
	}
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/podservices.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /podservices.js: status = %d", rec.Code)
	}
	code := strings.Join([]string{
		exportKeywordRE.ReplaceAllString(rec.Body.String(), ""),
		"const podServicesErrors = new Map();",
		slice("function fetchMissingPodServices() {", "// A Pod locked: what was read"),
		slice("function syncWebviewTile(pv, leaf, pod) {", "// The page a Webview tile shows instead of its view."),
	}, "\n")
	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const calls = [];
const summary = (id) => ({ pod_id: id, container_running: true, config_known: true,
  services: [{ name: "web", state: "running" }], views: [{ name: "site", title: "Site", mode: "iframe", service: "web" }] });
const base = {
  state: { pods: [], podServices: new Map() },
  isPodLocked: (p) => Boolean(p && p.locked),
  isPodOwner: (p) => Boolean(p && p.member_role === "owner"),
  fetchPodServices: (id) => { calls.push("fetch:" + id); return Promise.resolve(); },
  onPodServicesChanged: (id) => calls.push("changed:" + id),
  podPreviewHost: () => ({ dataset: {} }),
  webviewPageFor: () => ({ page: base.page }),
  renderWebviewStatePage: () => {}, releasePodPreviewView: () => {},
  page: "loading",
  Date, JSON, Promise, Map, Set, Array, Object, String, Boolean, Number, Math, console,
};
const ctx = vm.createContext(new Proxy(base, {
  has: () => true,
  get: (t, k) => (k in t ? t[k] : typeof k === "string" && !(k in globalThis) ? () => [] : globalThis[k]),
  set: (t, k, v) => { t[k] = v; return true; },
}));
vm.runInContext(process.env.SEC_CODE, ctx);
const run = (s) => vm.runInContext(s, ctx);

// A list with summaries: those Pods are seeded, the rest are read.
base.state.pods = [
  { id: "a", member_role: "viewer", services_summary: summary("a") },
  { id: "b", member_role: "owner" },
  { id: "c", member_role: "owner", services_summary: summary("c") },
  { id: "d", locked: true, services_summary: summary("d") },
];
run("fetchMissingPodServices()");
assert.deepEqual(calls.filter((c) => c.startsWith("fetch")), ["fetch:b"], "only the Pod with no summary is read: " + calls.join(" | "));
assert.deepEqual(calls.filter((c) => c.startsWith("changed")), ["changed:a", "changed:c"]);
assert.deepEqual([...base.state.podServices.keys()].sort(), ["a", "c"]);
assert.deepEqual(run("configuredViewNames")(base.state.podServices.get("a")), ["site"]);

// The next list (refreshPods runs often): held snapshots stay, nothing is read.
calls.length = 0;
const held = base.state.podServices.get("a");
base.state.pods[0].services_summary = summary("a");
base.state.pods[0].services_summary.services[0].state = "failed";
run("fetchMissingPodServices()");
assert.deepEqual(calls.filter((c) => c.startsWith("fetch")), ["fetch:b"], "b is still unread (its GET is deduplicated by fetchPodServices)");
assert.equal(base.state.podServices.get("a"), held, "a held snapshot is not replaced");

// An older server (no summaries): every Pod not held is read as before.
calls.length = 0;
base.state.podServices.clear();
base.state.pods = [{ id: "x" }, { id: "y" }];
run("fetchMissingPodServices()");
assert.deepEqual(calls, ["fetch:x", "fetch:y"]);

// A Webview tile: an owner's seeded snapshot is completed by one GET; a
// member's is not; a full snapshot or a failed read asks nothing.
calls.length = 0;
base.state.pods = [{ id: "c", member_role: "owner", services_summary: summary("c") }, { id: "a", member_role: "viewer", services_summary: summary("a") }];
run("fetchMissingPodServices()");
calls.length = 0;
const pv = {};
run("syncWebviewTile")(pv, { id: "t1", view: "site" }, base.state.pods[0]);
assert.deepEqual(calls, ["fetch:c"], "the owner's tile reads the full status");
calls.length = 0;
run("syncWebviewTile")(pv, { id: "t2", view: "site" }, base.state.pods[1]);
assert.deepEqual(calls, [], "a member's tile reads nothing");
run("podServicesErrors").set("c", "boom");
run("syncWebviewTile")(pv, { id: "t1", view: "site" }, base.state.pods[0]);
assert.deepEqual(calls, [], "no read again after a failed one");
run("podServicesErrors").delete("c");
base.state.podServices.set("c", run("normalizePodServices")({ ...summary("c"), config_path: "/workspace/etc/services.toml" }));
run("syncWebviewTile")(pv, { id: "t1", view: "site" }, base.state.pods[0]);
assert.deepEqual(calls, [], "a full snapshot reads nothing");
console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Pod list services summary VM test failed: %v\n%s", err, out)
	}
	if !strings.HasSuffix(strings.TrimSpace(string(out)), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
