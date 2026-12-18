package ui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The `>_` Pod terminal button is on every unlocked Pod row (running, idle,
// reaped, no vm record), green only while tmux_active, absent on a locked
// Pod's row; its click opens the terminal view without starting anything.
func TestSidebarPodTerminalButtonVM(t *testing.T) {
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
	for _, want := range []string{".pod-tmux-icon {", ".pod-tmux-icon.running {"} {
		if !strings.Contains(css, want) {
			t.Errorf("styles.css missing %q", want)
		}
	}
	// A plain click opens the sidebar's terminal; Shift+click adds a terminal
	// tile to the grid instead.
	if !strings.Contains(appJS, `case "open-pod-terminal":
      // Shift+click: a terminal tile of its own in the grid; plain click: the
      // right sidebar's terminal, as before.
      if (e.shiftKey) openTerminalTileForPod(el.dataset.podId);
      else openPodTerminalFromSidebar(el.dataset.podId);`) {
		t.Error(`app.js: "open-pod-terminal" must go through openPodTerminalFromSidebar (Shift+click: openTerminalTileForPod)`)
	}

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for sidebar terminal button VM test")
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
	escSection := slice("const ESC_MAP =", "function num(")
	pillSection := slice("function vmPill(vm, pod)", "const SPEAKER_ON_SVG")
	rowSection := slice("function renderPodSection(pod)", "function renderSidebar()")
	lockSection := slice("function isPodLocked(pod)", "// Fully scrub")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const calls = [];
const sandbox = {
  state: { pods: [], closedPods: new Set(), unreadCountByBot: new Map(), selectedLockedPodId: null },
  __selectedPodId: null,
  __mobile: false,
  __collapsed: false,
  POD_RUNNING_EMOJI: "R", POD_IDLE_EMOJI: "I", POD_LOCKED_EMOJI: "L",
  fmtCPU: () => "0%", fmtBytes: () => "0 B", fmtRelativeUntil: () => "soon", fmtCountdown: () => "4m 12s",
  getPodAutoLockExpiringInfo: (p) => (p.__warn ? { critical: false, pctLabel: "12%", untilIso: "" } : null),
  activePodBots: (p) => p.bots || [],
  renderBotWithTasks: () => "",
  podThreads: () => [],
  selectedBot: () => null,
  selectedPod: () => sandbox.state.pods.find((p) => p.id === sandbox.__selectedPodId) || null,
  selectBot: (id) => { calls.push(["selectBot", id]); },
  openUnlockPodModal: (id) => { calls.push(["unlock", id]); },
  openBotModal: (b, podId) => { calls.push(["botModal", podId]); },
  toast: (msg, kind, opts) => { calls.push(["toast", msg]); sandbox.__toastOpts = opts; },
  isMobileDrawerViewport: () => sandbox.__mobile,
  sidebarCollapsed: () => sandbox.__collapsed,
  setSidebarCollapsed: (v) => { calls.push(["collapse", v]); sandbox.__collapsed = v; },
  setWorkspaceView: (view, opts) => { calls.push(["view", view, Boolean(opts && opts.force)]); },
};
vm.createContext(sandbox);
vm.runInContext(process.env.SEC_ESC + process.env.SEC_LOCK + process.env.SEC_PILL + process.env.SEC_ROW, sandbox);

const pods = {
  running: { id: "p-run", slug: "run", bots: [{ id: "b1" }], vm_status: { state: "active", tmux_active: true } },
  idle: { id: "p-idle", slug: "idle", bots: [{ id: "b2" }], vm_status: { state: "idle_grace", tmux_active: false } },
  reaped: { id: "p-reaped", slug: "reaped", bots: [{ id: "b3" }], vm_status: { state: "reaped" } },
  novm: { id: "p-novm", slug: "novm", bots: [] },
  locked: { id: "p-locked", slug: "locked", locked: true, encrypted: true, bots: [], vm_status: { state: "locked", locked: true, encrypted: true } },
  // Encrypted, unlocked, in its auto-lock warning window (stale pod.locked from before the unlock).
  warn: { id: "p-warn", slug: "warn", locked: true, encrypted: true, __warn: true, bots: [{ id: "b4" }],
    vm_status: { state: "active", locked: false, encrypted: true, tmux_active: false } },
};
sandbox.state.pods = Object.values(pods);
const row = (p) => { sandbox.__p = p; return vm.runInContext("renderPodSection(__p)", sandbox); };
const btn = (html) => {
  const m = html.match(/<button[^>]*data-action="open-pod-terminal"[^>]*>/);
  return m ? m[0] : null;
};

for (const k of ["running", "idle", "reaped", "novm", "warn"]) {
  const b = btn(row(pods[k]));
  assert.ok(b, k + ": terminal button on every unlocked Pod row");
  assert.ok(b.includes('data-pod-id="' + pods[k].id + '"'), k);
  const running = k === "running";
  assert.equal(/class="[^"]*\brunning\b/.test(b), running, k + ": green only while tmux runs");
  assert.ok(b.includes(running ? 'aria-label="Open Pod terminal (running)"' : 'aria-label="Open Pod terminal (not running)"'), b);
  assert.ok(b.includes(running ? 'title="Pod terminal: running' : 'title="Pod terminal: not running'), b);
}
assert.ok(row(pods.warn).includes('data-action="pod-extend-unlock"'), "warn row keeps its auto-lock warning");
// The button sits in the same slot (just before "+") whatever the state.
assert.ok(/open-pod-terminal[^]*?<\/button>\s*<button[^>]*pod-add-bot/.test(row(pods.reaped)));
// Locked: no button, only the lock button it had before.
const lockedHTML = row(pods.locked);
assert.equal(btn(lockedHTML), null, "no terminal button on a locked Pod row");
assert.ok(lockedHTML.includes('data-action="open-unlock-pod"'));
// Each half of the locked check alone:
// (a) isPodLocked only: encrypted + locked, no vm record yet (vmPill draws the lock).
const lockedNoVM = { id: "p-lnv", slug: "lnv", locked: true, encrypted: true, bots: [] };
assert.equal(btn(row(lockedNoVM)), null, "locked Pod without vm_status: no button");
assert.ok(row(lockedNoVM).includes('data-action="open-unlock-pod"'));
// (b) vm state "locked" only: the Pod record lacks "encrypted" (isPodLocked is false),
// vm_status says locked; vmPill draws the lock on vm state too, so the button must not show.
const vmLockedOnly = { id: "p-vlo", slug: "vlo", bots: [], vm_status: { state: "locked", locked: true, encrypted: true } };
assert.equal(vm.runInContext("isPodLocked", sandbox)(vmLockedOnly), false);
assert.equal(btn(row(vmLockedOnly)), null, "vm state locked: no button");
assert.ok(row(vmLockedOnly).includes('data-action="open-unlock-pod"'));

// Live: tmux flipping, and lock/unlock, change the next render.
pods.idle.vm_status.tmux_active = true;
assert.ok(/\brunning\b/.test(btn(row(pods.idle)).match(/class="[^"]*"/)[0]));
pods.idle.vm_status.tmux_active = false;
assert.ok(!/\brunning\b/.test(btn(row(pods.idle)).match(/class="[^"]*"/)[0]));
pods.warn.vm_status = { state: "locked", locked: true, encrypted: true };
assert.equal(btn(row(pods.warn)), null, "locking (vm_status event) hides it");
pods.warn.vm_status = { state: "active", locked: false, encrypted: true, tmux_active: true };
assert.ok(/\brunning\b/.test(btn(row(pods.warn))), "unlocking brings it back, green with tmux");

// Clicks.
const click = (id) => { calls.length = 0; sandbox.__id = id; vm.runInContext("openPodTerminalFromSidebar(__id)", sandbox); return calls.slice(); };
assert.deepEqual(click(pods.reaped.id), [["selectBot", "b3"], ["view", "terminal", true]], "reaped: select its bot, open terminal view");
sandbox.__selectedPodId = pods.reaped.id;
assert.deepEqual(click(pods.reaped.id), [["view", "terminal", true]], "already selected: just open the view");
sandbox.__selectedPodId = pods.running.id;
const noBots = click(pods.novm.id);
assert.equal(noBots.length, 1);
assert.equal(noBots[0][0], "toast", "no bots: explain, do not open another Pod's terminal");
sandbox.__toastOpts.onAction();
assert.deepEqual(calls[calls.length - 1], ["botModal", "p-novm"]);
assert.deepEqual(click(pods.locked.id), [["unlock", "p-locked"]], "a stale click on a locked Pod asks to unlock");
assert.deepEqual(click(pods.warn.id), [["selectBot", "b4"], ["view", "terminal", true]], "encrypted unlocked Pod opens its terminal");
assert.deepEqual(click("missing"), []);
sandbox.__mobile = true;
sandbox.__collapsed = false;
assert.deepEqual(click(pods.idle.id), [["selectBot", "b2"], ["collapse", true], ["view", "terminal", true]], "mobile: close the drawer");
console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_ESC="+escSection, "SEC_LOCK="+lockSection, "SEC_PILL="+pillSection, "SEC_ROW="+rowSection)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sidebar terminal button VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
