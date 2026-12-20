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
	if iPane := strings.Index(esc, "if (state.paneMenuOpen) {"); iPane < 0 || iPane > iLeave {
		t.Fatal("app.js: Escape must close the pane menu before it leaves a shown tool tile")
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
const el = (cls, parent = null, extra = {}) => ({ cls, closest(sel) { for (let n = this; n; n = n.parent) if (sel.split(",").some((s) => n.cls === s.trim().slice(1))) return n; return null; }, parent, ...extra });
const filesHost = el("files-tile-host");
const previewHost = el("preview-tile-host");
const termHost = el("term-tile-host");
const xtermTa = el("xterm-helper-textarea", el("xterm", termHost), { tagName: "TEXTAREA" });
const previewPath = el("pod-preview-path", previewHost, { tagName: "INPUT" });
const previewWidth = el("pod-preview-dim", previewHost, { tagName: "input" });
const bookmarkName = el("pod-preview-bookmark-save-input", previewHost, { tagName: "INPUT" });
const presetSelect = el("pod-preview-preset-select", previewHost, { tagName: "SELECT" });
const renameInput = el("ws-rename-input", filesHost, { tagName: "INPUT" });
const composer = el("composer-input", el("chat-tile"), { tagName: "TEXTAREA" });
const editable = el("note-body", filesHost, { isContentEditable: true });
const button = el("pod-preview-go", previewHost, { tagName: "BUTTON" });
const bodyClasses = new Set();
const sb = {
  shown: null, modal: false, dragging: false,
  narrowShownToolLeaf: () => sb.shown,
  isModalOpen: () => sb.modal,
  contextMenu: null, activeWsContextMenu: null,
  state: { userMenuOpen: false, paneMenuOpen: false },
  document: {
    activeElement: null,
    body: { classList: { contains: (c) => bodyClasses.has(c) } },
    querySelector: (sel) => (sel === ".is-tile-dragging" && sb.dragging ? {} : null),
  },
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
sb.shown = { id: "t3", kind: "preview" };
for (const [name, field] of [["Preview path", previewPath], ["Preview size (lowercase tagName)", previewWidth], ["bookmark name", bookmarkName], ["preset select", presetSelect], ["Files rename", renameInput], ["chat composer", composer], ["contenteditable", editable]]) {
  assert.equal(leaves(field), false, name + " as target: the field keeps Escape");
  sb.document.activeElement = field;
  assert.equal(leaves(previewHost), false, name + " focused, key aimed elsewhere: the field keeps Escape");
  sb.document.activeElement = null;
}
assert.equal(leaves(button), true, "a button in the tool is no text field");
sb.document.activeElement = button;
assert.equal(leaves(button), true);
sb.document.activeElement = null;
bodyClasses.add("ws-resizing"); assert.equal(leaves(previewHost), false, "a split resize is in progress"); bodyClasses.clear();
sb.dragging = true; assert.equal(leaves(previewHost), false, "a tile is being dragged"); sb.dragging = false;
assert.equal(leaves(filesHost, { defaultPrevented: true }), false, "a handler took the key");
sb.modal = true; assert.equal(leaves(filesHost), false, "a modal is open"); sb.modal = false;
sb.state.paneMenuOpen = true; assert.equal(leaves(filesHost), false, "the switcher's menu is open"); sb.state.paneMenuOpen = false;
sb.state.userMenuOpen = true; assert.equal(leaves(filesHost), false); sb.state.userMenuOpen = false;
sb.contextMenu = { el: {} }; assert.equal(leaves(filesHost), false, "a context menu is open"); sb.contextMenu = null;
sb.activeWsContextMenu = { el: {} }; assert.equal(leaves(filesHost), false, "a Files context menu is open"); sb.activeWsContextMenu = null;
assert.equal(leaves(filesHost), true);
// The keydown handler's Escape branch, run as it is: the switcher's menu
// closes first, the next Escape leaves the tool, and a focused field is
// blurred with the tool kept.
const calls = [];
Object.assign(sb, {
  closeComposerMenus: () => false,
  closeUserMenu: () => calls.push("closeUserMenu"),
  closeModal: () => calls.push("closeModal"),
  closePaneMenu: () => { calls.push("closePaneMenu"); sb.state.paneMenuOpen = false; },
  showNarrowChat: () => { calls.push("showNarrowChat"); sb.shown = null; },
  podPreviewCtrlForEl: (n) => (n && n.closest && n.closest(".preview-tile-host") ? sb.pv : null),
  togglePodPreviewBookmarks: (pv, open) => { calls.push("bookmarks:" + open); pv.bookmarksOpen = Boolean(open); },
  podPreviewHost: () => ({ querySelector: (sel) => (sel === '[data-action="pod-preview-toggle-bookmarks"]' ? bookmarksToggle : null) }),
  pv: null,
});
vm.runInContext("function escBranch(e) {\n" + process.env.ESC_CODE + "\n}", sb);
const press = (target) => {
  const e = { key: "Escape", target, defaultPrevented: false, preventDefault() { this.defaultPrevented = true; } };
  vm.runInContext("escBranch", sb)(e);
  return e;
};
sb.shown = { id: "t1", kind: "files" };
sb.state.paneMenuOpen = true;
calls.length = 0;
press(filesHost);
assert.deepEqual(calls, ["closePaneMenu"], "Escape closes the pane menu first, the tool stays");
assert.ok(sb.shown, "the tool is still shown after the menu closed");
press(filesHost);
assert.deepEqual(calls, ["closePaneMenu", "showNarrowChat"], "the next Escape leaves the tool");
sb.shown = { id: "t3", kind: "preview" };
let blurred = 0;
previewPath.blur = () => { blurred += 1; };
sb.document.activeElement = previewPath;
calls.length = 0;
const ev = press(previewPath);
assert.deepEqual(calls, [], "Escape in the Preview path field does not leave the tool");
assert.equal(blurred, 1, "it blurs the field, as before tool tiles");
assert.ok(ev.defaultPrevented);
assert.ok(sb.shown);
sb.document.activeElement = null;
// A Preview tile's bookmarks panel open (inline, not a menu): Escape on its
// ★ toggle or on a bookmark closes the panel, puts the focus on ★ and keeps
// the tool; the next Escape leaves the tool. In the panel's name field the
// field keeps Escape (it blurs), and a closed panel changes nothing.
let toggleFocused = 0;
const bookmarksToggle = el("pod-preview-bookmarks-toggle", previewHost, { tagName: "BUTTON", focus() { toggleFocused += 1; } });
const bookmarkOpen = el("pod-preview-bookmark-open", el("pod-preview-bookmarks", previewHost), { tagName: "BUTTON" });
for (const target of [bookmarksToggle, bookmarkOpen]) {
  sb.shown = { id: "t3", kind: "preview" };
  sb.pv = { bookmarksOpen: true };
  sb.document.activeElement = target;
  calls.length = 0;
  toggleFocused = 0;
  const e1 = press(target);
  assert.deepEqual(calls, ["bookmarks:false"], "Escape closes the bookmarks panel first");
  assert.equal(sb.pv.bookmarksOpen, false);
  assert.equal(toggleFocused, 1, "the focus goes back to the toggle");
  assert.ok(e1.defaultPrevented);
  assert.ok(sb.shown, "the tool stays shown");
  press(target);
  assert.deepEqual(calls, ["bookmarks:false", "showNarrowChat"], "the next Escape leaves the tool");
}
sb.shown = { id: "t3", kind: "preview" };
sb.pv = { bookmarksOpen: true };
bookmarkName.blur = () => { calls.push("blur"); };
sb.document.activeElement = bookmarkName;
calls.length = 0;
press(bookmarkName);
assert.deepEqual(calls, ["blur"], "the bookmark name field keeps Escape: it blurs, the panel stays");
assert.equal(sb.pv.bookmarksOpen, true);
sb.document.activeElement = bookmarksToggle;
sb.pv = { bookmarksOpen: false };
calls.length = 0;
press(bookmarksToggle);
assert.deepEqual(calls, ["showNarrowChat"], "a closed panel: Escape leaves the tool as before");
// With every tile side by side (no tool shown), an open panel still closes.
sb.shown = null;
sb.pv = { bookmarksOpen: true };
calls.length = 0;
press(bookmarksToggle);
assert.deepEqual(calls, ["bookmarks:false"]);
sb.document.activeElement = null;
console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code, "ESC_CODE="+esc)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Escape VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
