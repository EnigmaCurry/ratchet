package ui

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The left sidebar's state is this tab's own: the stored preference is shared
// by every tab and is only where a tab starts. Another tab closing its sidebar
// (writing "collapsed") does not change this tab's sidebar or its grid's layout
// mode: three chats and Files at 1600 px with this tab's sidebar open stay
// tucked, not laid out wide as if the sidebar were closed. A storage that
// refuses the write does not stop the toggle.
func TestLeftSidebarStateIsPerTabVM(t *testing.T) {
	_, slice := appJSForVM(t)
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the per-tab sidebar VM test")
	}
	code := strings.Join([]string{
		tilesScriptForVM(t),
		slice("// This tab's left sidebar: open or collapsed.", "function toggleSidebar()"),
		slice("// The grid's layout mode for `root`", "// The header's tile switcher shows"),
	}, "\n")
	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const store = new Map();
const classes = new Set();
const sb = {
  window: { innerWidth: 1600 },
  document: { documentElement: { clientWidth: 0 }, hidden: false, body: { classList: { contains: (c) => classes.has(c), toggle: (c, v) => (v ? classes.add(c) : classes.delete(c)) } } },
  localStorage: { getItem: (k) => (store.has(k) ? store.get(k) : null), setItem: (k, v) => store.set(k, String(v)) },
  storageGet: (k) => (store.has(k) ? store.get(k) : null),
  // The app's storageSet: a write that throws (storage full or disabled) is dropped.
  storageSet: (k, v) => { try { sb.localStorage.setItem(k, v); } catch {} },
  isMobileDrawerViewport: () => false,
  pushMobileBackLayer() {}, popMobileBackLayer() {}, renderHeader() {}, syncResponsiveWorkspaceMode() {}, syncAvatarTVMeta() {},
  lastWorkspaceLayoutKey: null,
  requestAnimationFrame() {}, fitActiveTerminal() {},
  state: { tileRoot: null },
};
vm.createContext(sb);
const run = (src) => vm.runInContext(src, sb);
const chat = (id) => ({ type: "leaf", id, botId: "b-" + id, podId: "p" });
const files = { type: "leaf", id: "f", kind: "files", podId: "p", follow: true };
const split = (id, ratio, a, b) => ({ type: "split", id, dir: "horizontal", ratio, a, b });
sb.state.tileRoot = split("s0", 0.8, split("s1", 0.333, chat("c1"), split("s2", 0.5, chat("c2"), chat("c3"))), files);

store.set("ratchet.sidebar", "open");
run(process.env.SEC_CODE);
assert.equal(run("sidebarCollapsed()"), false, "before boot: the stored preference");
run("setSidebarCollapsed(sidebarCollapsed(), { skipHistory: true })"); // boot
assert.equal(run("currentTileLayoutMode()"), "tucked", "this tab's sidebar open: the tools do not fit");

store.set("ratchet.sidebar", "collapsed"); // another tab closes its sidebar
assert.equal(run("sidebarCollapsed()"), false, "this tab's sidebar is still open");
assert.equal(run("currentTileLayoutMode()"), "tucked", "and its layout mode does not change");

run("setSidebarCollapsed(!sidebarCollapsed())"); // this tab's Ctrl+B closes it
assert.equal(run("sidebarCollapsed()"), true);
assert.equal(classes.has("sidebar-collapsed"), true);
assert.equal(run("currentTileLayoutMode()"), "wide");

store.set("ratchet.sidebar", "open"); // another tab opens its sidebar
assert.equal(run("sidebarCollapsed()"), true, "this tab's stays closed");
assert.equal(run("currentTileLayoutMode()"), "wide");
assert.equal(store.get("ratchet.sidebar"), "open", "the last toggle in any tab is what a new tab starts with");

// Storage full or disabled: the toggle still works in this tab (the app
// boots through setSidebarCollapsed, so a throw here would leave no chat).
sb.localStorage.setItem = () => { throw new Error("QuotaExceededError"); };
run("setSidebarCollapsed(false, { skipHistory: true })");
assert.equal(run("sidebarCollapsed()"), false);
assert.equal(classes.has("sidebar-collapsed"), false);
console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("per-tab sidebar VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
