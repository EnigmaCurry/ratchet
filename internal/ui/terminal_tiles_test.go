package ui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// Terminal controllers are per tile (keyed by tile id, bound to one Pod), each
// tile's parts are looked up inside its own host (no fixed element ids), and
// the WebSocket names the tile's tmux view (?view=<tileId>).
func TestTerminalTileControllersVM(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/app.js", nil)
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js: %d", rec.Code)
	}
	appJS := rec.Body.String()
	for _, gone := range []string{"terminalsByPod", "disposeOtherPodTerminals", `id="ws-xterm-stage"`, `id="term-toolbar"`, `id="term-countdown"`, "#ws-xterm-stage", "#term-toolbar", "#term-countdown"} {
		if strings.Contains(appJS, gone) {
			t.Errorf("app.js still contains %q", gone)
		}
	}

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for terminal tile VM test")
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
	registry := slice("function getTerminalTileCtrl(tileId)", "function fmtCountdown(iso)")
	connect := slice("function connectPodTerminal(", "// Detach one tile from its Pod's tmux")
	check := slice("async function checkTerminalStatus(", "function sendTerminalResize(")

	// Only the user's Start click ever starts tmux: exactly one call site asks
	// for mode "start", and it is the term-start action.
	startCalls := regexp.MustCompile(`connectPodTerminal\([^)]*"start"`).FindAllStringIndex(appJS, -1)
	if len(startCalls) != 1 {
		t.Fatalf("app.js has %d connectPodTerminal(..., \"start\") calls, want exactly 1 (the Start button)", len(startCalls))
	}
	if !strings.Contains(appJS[max(0, startCalls[0][0]-200):startCalls[0][0]], `case "term-start":`) {
		t.Fatal(`the only connectPodTerminal(..., "start") must be the "term-start" action`)
	}

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const sockets = [];
function makeHost() {
  const stage = { clientWidth: 100, clientHeight: 100 };
  return {
    hidden: false,
    dataset: {},
    innerHTML: "",
    querySelector(sel) { return sel === '[data-term-slot="stage"]' ? stage : null; },
  };
}
// The terminal migrated from the old right sidebar keeps the tile id "sidebar".
const sidebarHost = makeHost();
const gridHost = makeHost();
const hosts = { sidebar: sidebarHost, "leaf-1-abcde": gridHost };
const sandbox = {
  // A terminal tile's host, found in #main by its tmux view id.
  document: {
    querySelector: (sel) => {
      const m = sel.match(/^#main \.term-tile-host\[data-term-tile="([^"]*)"\]$/);
      return m ? hosts[m[1]] || null : null;
    },
  },
  refreshTerminalTileHead: () => {},
  state: { terminalsByTile: new Map(), terminalDetachedTilePods: new Set() },
  WebSocket: class {
    constructor(url) { this.url = url; this.readyState = 0; this.closed = false; sockets.push(this); }
    close() { this.closed = true; }
  },
  window: {
    location: { protocol: "https:", host: "ratchet.example" },
    Terminal: class {
      constructor() { this.cols = 90; this.rows = 30; this.disposed = false; }
      open() {}
      loadAddon() {}
      onData() {}
      onBinary() {}
      onResize() {}
      dispose() { this.disposed = true; }
      write() {}
    },
  },
  TextEncoder,
  terminalSessionHTML: () => "<div class=term-session></div>",
  renderTerminalOff: () => {},
  observeTerminalResize: () => {},
  sendTerminalResize: () => {},
  fitTerminalCtrl: () => {},
  handleTerminalTextMessage: () => {},
  startTerminalCountdown: () => {},
  api: () => new Promise((r) => statusQueue.push(r)),
  clearInterval: () => {},
  setInterval: () => 0,
  setTimeout: (fn) => { queueMicrotask(fn); return 0; },
  renderTerminalChecking: () => {},
  renderTerminalLocked: () => {},
  isPodLocked: () => false,
  renderSidebar: () => {},
  updateTerminalToolbar: () => {},
  renderTerminalHost: () => {},
  handleTerminalLockedMessage: () => {},
};
const statusQueue = [];
const flush = () => new Promise((r) => setImmediate(r));
sandbox.WebSocket.OPEN = 1;
sandbox.WebSocket.CONNECTING = 0;
vm.createContext(sandbox);
vm.runInContext(process.env.SEC_REG + process.env.SEC_CONNECT + process.env.SEC_CHECK, sandbox);
const run = (code) => vm.runInContext(code, sandbox);

assert.equal(run("terminalTileHost('sidebar')"), sidebarHost);
assert.equal(run("terminalTileHost('other')"), null);
assert.equal(run("terminalTileHost('leaf-1-abcde')"), gridHost);
assert.equal(run("terminalTileHost('bad id\"]')"), null, "a non view id never reaches a selector");

// One controller per tile, bound to a Pod.
const a = run("bindTerminalTile('sidebar', 'pod-a')");
assert.equal(a.tileId, "sidebar");
assert.equal(a.podId, "pod-a");
assert.equal(a.status, "idle");
assert.equal(run("bindTerminalTile('sidebar', 'pod-a')"), a, "rebinding to the same Pod keeps the controller");
assert.equal(run("terminalCtrlsForPod('pod-a')").length, 1);
assert.equal(run("terminalCtrlsForPod('pod-b')").length, 0);

// Two tiles on one Pod are independent controllers.
const t2 = run("bindTerminalTile('t2', 'pod-a')");
assert.notEqual(t2, a);
assert.equal(run("terminalCtrlsForPod('pod-a')").length, 2);
run("state.terminalsByTile.delete('t2')");

// A detached tile that moves to another Pod comes back detached.
a.status = "detached";
const b = run("bindTerminalTile('sidebar', 'pod-b')");
assert.notEqual(b, a);
assert.equal(b.podId, "pod-b");
assert.equal(b.status, "idle");
assert.equal(run("state.terminalDetachedTilePods.has('sidebar\\npod-a')"), true);
const a2 = run("bindTerminalTile('sidebar', 'pod-a')");
assert.equal(a2.status, "detached", "remembered detached");
assert.equal(run("state.terminalDetachedTilePods.size"), 0);
// A live tile that moves away is just let go (re-checked next time).
a2.status = "live";
run("bindTerminalTile('sidebar', 'pod-b')");
assert.equal(run("bindTerminalTile('sidebar', 'pod-a')").status, "idle");

// Locking or stopping a Pod forgets its detached memory.
run("bindTerminalTile('sidebar', 'pod-a')").status = "detached";
run("bindTerminalTile('sidebar', 'pod-b')");
run("disposePodTerminals('pod-a', { status: 'locked' })");
assert.equal(run("state.terminalDetachedTilePods.size"), 0);

// connectPodTerminal opens the tile's own view.
const pod = { id: "pod a/1", encrypted: false };
sandbox.__pod = pod;
run("connectPodTerminal(__pod, 'start')");
assert.equal(sockets.length, 0, "no tile id: no terminal (there is no sidebar host to fall back on)");
run("connectPodTerminal(__pod, 'start', 'sidebar')");
assert.equal(sockets.length, 1);
const u = new URL(sockets[0].url);
assert.equal(u.protocol, "wss:");
assert.equal(u.pathname, "/api/pods/pod%20a%2F1/terminal/ws");
assert.equal(u.searchParams.get("mode"), "start");
assert.equal(u.searchParams.get("view"), "sidebar");
assert.equal(u.searchParams.get("cols"), "90");
assert.equal(sidebarHost.dataset.termTile, "sidebar");
assert.equal(sidebarHost.dataset.podId, "pod a/1");
const live = run("getTerminalTileCtrl('sidebar')");
assert.equal(live.podId, "pod a/1");
assert.equal(live.status, "connecting");

// Another tile connects its own view, beside the first.
run("connectPodTerminal(__pod, 'attach', 'leaf-1-abcde')");
assert.equal(sockets.length, 2);
assert.equal(new URL(sockets[1].url).searchParams.get("view"), "leaf-1-abcde");
assert.equal(gridHost.dataset.termTile, "leaf-1-abcde");
assert.equal(run("terminalCtrlsForPod('pod a/1')").length, 2);
run("disposeTerminalTile('leaf-1-abcde', { status: 'off' }); state.terminalsByTile.delete('leaf-1-abcde')");
assert.equal(sockets[1].closed, true, "closing a grid tile closes its socket");

// Disposing a tile closes only its socket and terminal.
const term = live.term;
live.ws.readyState = 1;
run("disposeTerminalTile('sidebar', { status: 'detached' })");
assert.equal(sockets[0].closed, true);
assert.equal(term.disposed, true);
assert.equal(live.status, "detached");

(async () => {
  const podA = { id: "pod-a" };
  const podB = { id: "pod-b" };
  sandbox.__podA = podA;
  sandbox.__podB = podB;
  sandbox.__host = makeHost();
  run("state.terminalsByTile.clear()");

  // A status check that comes back after its tile moved to another Pod does
  // nothing (stillBound); one that is still bound attaches.
  let n = sockets.length;
  let p = run("checkTerminalStatus(bindTerminalTile('sidebar', 'pod-a'), __podA, __host)");
  run("bindTerminalTile('sidebar', 'pod-b')");
  statusQueue.shift()({ active: true });
  await p;
  assert.equal(sockets.length, n, "a stale status check must not connect");
  assert.equal(run("getTerminalTileCtrl('sidebar').podId"), "pod-b");
  run("state.terminalsByTile.clear()");
  p = run("checkTerminalStatus(bindTerminalTile('sidebar', 'pod-a'), __podA, __host)");
  statusQueue.shift()({ active: true });
  await p;
  assert.equal(sockets.length, n + 1, "a bound status check attaches");
  assert.equal(new URL(sockets[sockets.length - 1].url).searchParams.get("mode"), "attach");

  // Rebinding a tile disposes its live connection (no leaked socket or xterm).
  const s1 = sockets[sockets.length - 1];
  const c1 = run("getTerminalTileCtrl('sidebar')");
  const t1 = c1.term;
  s1.readyState = 1;
  run("bindTerminalTile('sidebar', 'pod-b')");
  assert.equal(s1.closed, true, "rebinding closes the old WebSocket");
  assert.equal(t1.disposed, true, "rebinding disposes the old xterm");
  assert.equal(s1.onmessage, null);

  // A socket that closes, whose tile then moves to another Pod while the
  // status is re-checked, must not reconnect the old Pod (onclose guard).
  run("state.terminalsByTile.clear()");
  run("connectPodTerminal(__podA, 'attach', 'sidebar')");
  const s2 = sockets[sockets.length - 1];
  s2.onclose();
  run("bindTerminalTile('sidebar', 'pod-b')").status = "checking";
  await flush();
  n = sockets.length;
  statusQueue.shift()({ active: true });
  await flush();
  assert.equal(sockets.length, n, "a closed socket of a rebound tile must not reconnect");
  assert.equal(run("getTerminalTileCtrl('sidebar').podId"), "pod-b");
  // Control: with the tile still bound, the same close re-attaches.
  run("state.terminalsByTile.clear()");
  run("connectPodTerminal(__podA, 'attach', 'sidebar')");
  sockets[sockets.length - 1].onclose();
  await flush();
  n = sockets.length;
  statusQueue.shift()({ active: true });
  await flush();
  assert.equal(sockets.length, n + 1, "a bound tile re-attaches after a dropped socket");
  assert.equal(new URL(sockets[sockets.length - 1].url).searchParams.get("mode"), "attach");

  // tmux turning on (pod_vm_status) never starts or attaches anything by
  // itself: a stale "off" tile just goes back to idle.
  run("state.terminalsByTile.clear()");
  const off = run("bindTerminalTile('sidebar', 'pod-a')");
  off.status = "off";
  const connects = [];
  const realConnect = sandbox.connectPodTerminal;
  sandbox.connectPodTerminal = (...a) => connects.push(a);
  n = sockets.length;
  run("syncPodTerminalsOnVMStatus(__podA, false, true)");
  await flush();
  assert.equal(off.status, "idle");
  assert.equal(connects.length, 0, "tmux turning on must not connect a tile");
  assert.equal(sockets.length, n);
  // tmux turning off: a detached tile becomes off, and forgets.
  off.status = "detached";
  run("state.terminalDetachedTilePods.add('t9\\npod-a')");
  run("syncPodTerminalsOnVMStatus(__podA, true, false)");
  assert.equal(off.status, "off");
  assert.equal(run("state.terminalDetachedTilePods.size"), 0);
  assert.equal(connects.length, 0);
  sandbox.connectPodTerminal = realConnect;
  console.log("ok");
})().catch((e) => { console.error(e); process.exit(1); });
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_REG="+registry, "SEC_CONNECT="+connect, "SEC_CHECK="+check)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("terminal tile VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
