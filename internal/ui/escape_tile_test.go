package ui

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Escape with a tool tile shown in place of the chats returns to them, unless
// a menu or modal is open (Escape closes that first), focus is inside a
// terminal tile (xterm needs Escape), or another handler took the key; with no
// tool shown it does nothing new. The keydown handler asks before it blurs.
func TestEscapeLeavesShownToolTileVM(t *testing.T) {
	_, slice := appJSForVM(t)
	esc := slice(`  if (e.key === "Escape") {
    if (closeComposerMenus({ returnFocus: true })) {`, "\n});\n")
	iLeave := strings.Index(esc, "if (escapeLeavesShownToolTile(e)) {")
	iBlur := strings.Index(esc, "active.blur();")
	iModal := strings.Index(esc, "if (isModalOpen()) {")
	if iLeave < 0 || iBlur < 0 || iModal < 0 || !(iModal < iLeave && iLeave < iBlur) {
		t.Fatalf("app.js: the Escape branch must ask escapeLeavesShownToolTile after the menus and modals and before blurring:\n%s", esc)
	}
	if !strings.Contains(esc[iLeave:iBlur], "showNarrowChat();") {
		t.Fatal("app.js: Escape leaving a tool tile must go back through showNarrowChat")
	}
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the Escape VM test")
	}
	code := slice("// Escape with a tool tile shown in place of the chats", "document.addEventListener(\"keydown\"")
	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const el = (cls, parent = null) => ({ cls, closest(sel) { for (let n = this; n; n = n.parent) if (sel.split(",").some((s) => n.cls === s.trim().slice(1))) return n; return null; }, parent });
const filesHost = el("files-tile-host");
const termHost = el("term-tile-host");
const xtermTa = el("xterm-helper-textarea", el("xterm", termHost));
const sb = {
  shown: null, modal: false,
  narrowShownToolLeaf: () => sb.shown,
  isModalOpen: () => sb.modal,
  contextMenu: null, activeWsContextMenu: null,
  state: { userMenuOpen: false, paneMenuOpen: false },
  document: { activeElement: null },
};
vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
const leaves = (target, extra = {}) => vm.runInContext("escapeLeavesShownToolTile", sb)({ key: "Escape", target, defaultPrevented: false, ...extra });
assert.equal(leaves(filesHost), false, "no tool shown: nothing to leave");
sb.shown = { id: "t1", kind: "files" };
assert.equal(leaves(filesHost), true, "a Files tile shown: back to the chats");
sb.document.activeElement = xtermTa;
sb.shown = { id: "t2", kind: "terminal" };
assert.equal(leaves(xtermTa), false, "focus in the terminal: Escape is the program's");
sb.document.activeElement = null;
assert.equal(leaves(termHost), false, "a key aimed at the terminal tile");
assert.equal(leaves(filesHost), true, "a terminal shown but not focused: back to the chats");
assert.equal(leaves(filesHost, { defaultPrevented: true }), false, "a handler took the key");
sb.modal = true; assert.equal(leaves(filesHost), false, "a modal is open"); sb.modal = false;
sb.state.paneMenuOpen = true; assert.equal(leaves(filesHost), false, "the switcher's menu is open"); sb.state.paneMenuOpen = false;
sb.state.userMenuOpen = true; assert.equal(leaves(filesHost), false); sb.state.userMenuOpen = false;
sb.contextMenu = { el: {} }; assert.equal(leaves(filesHost), false, "a context menu is open"); sb.contextMenu = null;
sb.activeWsContextMenu = { el: {} }; assert.equal(leaves(filesHost), false, "a Files context menu is open"); sb.activeWsContextMenu = null;
assert.equal(leaves(filesHost), true);
console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Escape VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
