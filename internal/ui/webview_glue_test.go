package ui

import (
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
