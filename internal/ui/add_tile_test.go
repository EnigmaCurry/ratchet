package ui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// appJSForVM returns the served /app.js and a slicer that cuts it between two
// markers (failing the test when either is missing).
func appJSForVM(t *testing.T) (string, func(start, end string) string) {
	t.Helper()
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/app.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js: status = %d", rec.Code)
	}
	appJS := rec.Body.String()
	return appJS, func(start, end string) string {
		t.Helper()
		s := strings.Index(appJS, start)
		if s < 0 {
			t.Fatalf("app.js missing start marker %q", start)
		}
		e := strings.Index(appJS[s:], end)
		if e <= 0 {
			t.Fatalf("app.js missing end marker %q after %q", end, start)
		}
		return appJS[s : s+e]
	}
}

// "＋ Tile" and the Pod row's menu: the header button carries the focused
// chat's Pod; its menu offers Terminal, Files and (when Preview is on) Preview
// tiles for that Pod, and asks to unlock a locked Pod; each entry adds that
// kind of tile; the Pod row's menu (right-click or long-press the row) offers
// the same tiles, a new bot and the settings, or only Unlock and settings on a
// locked Pod, anchored on the row's ⚙ button.
func TestAddTileMenusVM(t *testing.T) {
	appJS, slice := appJSForVM(t)
	for _, want := range []string{
		`case "open-add-tile-menu":
      openAddTileMenu(el);`,
		`case "add-tool-tile":
      closePaneMenu();
      addToolTileForPod(el.dataset.kind, el.dataset.podId);`,
	} {
		if !strings.Contains(appJS, want) {
			t.Errorf("app.js click delegation missing %q", want)
		}
	}
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the ＋ Tile VM test")
	}
	code := strings.Join([]string{
		slice("const ESC_MAP =", "function num("),
		slice("function contextMenuItemHTML(", "// ----"),
		slice("function toolTileKindLabel(kind)", "function createToolTileShellEl("),
		slice("function addToolTileKinds()", "// The Pod's terminal tiles, in the order"),
		slice("function handleSidebarRowContextMenu(e)", "// This browser has tried"),
	}, "\n")
	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const calls = [];
const pods = [
  { id: "p-web", slug: "web", display_name: "Web <app>" },
  { id: "p-vault", slug: "vault", locked: true },
];
const sb = {
  state: { pods, podPreviewEnabled: false, podPreviewCdpEnabled: false },
  contextMenu: null,
  isAnyPodPreviewEnabled: () => Boolean(sb.state.podPreviewEnabled || sb.state.podPreviewCdpEnabled),
  isPodLocked: (p) => Boolean(p && p.locked),
  openUnlockPodModal: (id) => calls.push(["unlock", id]),
  openContextMenu: (trigger, items, point) => calls.push(["menu", trigger, items, point || null]),
  closeContextMenu: () => calls.push(["closeMenu"]),
  openTerminalTileForPod: (id) => calls.push(["terminal", id]),
  openFilesTileForPod: (id) => calls.push(["files", id]),
  openPreviewTileForPod: (id) => calls.push(["preview", id]),
  openBotMenu: () => calls.push(["botMenu"]),
  openTaskMenu: () => calls.push(["taskMenu"]),
};
vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
const run = (expr, vars) => { Object.assign(sb, vars || {}); return vm.runInContext(expr, sb); };
const attr = (tag, name) => { const m = tag.match(new RegExp(name + '="([^"]*)"')); return m ? m[1] : ""; };
const items = (html) => (html.match(/<button[^>]*>/g) || []).map((b) => [attr(b, "data-action"), attr(b, "data-kind"), attr(b, "data-pod-id")]);

// The header button.
let btn = run("renderAddTileButton(__p)", { __p: pods[0] });
assert.ok(btn.includes('data-action="open-add-tile-menu"') && btn.includes('data-pod-id="p-web"'), btn);
assert.ok(btn.includes("Add a Terminal or Files tile for Web &lt;app&gt;"), "names the kinds and the Pod, escaped: " + btn);
assert.ok(btn.includes('aria-haspopup="menu"'));
sb.state.podPreviewEnabled = true;
assert.ok(run("renderAddTileButton(__p)").includes("Add a Terminal, Files or Preview tile"), "Preview named when it is on");

// Its menu.
const trigger = (podId) => ({ dataset: { podId } });
calls.length = 0;
run("openAddTileMenu(__t)", { __t: trigger("p-web") });
assert.equal(calls.length, 1);
assert.deepEqual(items(calls[0][2]), [["add-tool-tile", "terminal", "p-web"], ["add-tool-tile", "files", "p-web"], ["add-tool-tile", "preview", "p-web"]]);
assert.ok(calls[0][2].includes("Terminal tile") && calls[0][2].includes("&gt;_"));
sb.state.podPreviewEnabled = false;
sb.state.podPreviewCdpEnabled = true;
calls.length = 0;
run("openAddTileMenu(__t)");
assert.equal(items(calls[0][2]).length, 3, "Live Chrome alone also allows Preview");
sb.state.podPreviewCdpEnabled = false;
calls.length = 0;
run("openAddTileMenu(__t)");
assert.deepEqual(items(calls[0][2]).map((x) => x[1]), ["terminal", "files"], "no Preview entry when Preview is off");
calls.length = 0;
run("openAddTileMenu(__t)", { __t: trigger("p-vault") });
assert.deepEqual(calls, [["unlock", "p-vault"]], "a locked Pod asks to unlock");
calls.length = 0;
run("openAddTileMenu(__t)", { __t: trigger("gone") });
assert.deepEqual(calls, [], "a gone Pod: nothing");

// Each entry adds its kind of tile.
for (const kind of ["terminal", "files"]) {
  calls.length = 0;
  run("addToolTileForPod(__k, 'p-web')", { __k: kind });
  assert.deepEqual(calls, [[kind, "p-web"]]);
}
calls.length = 0;
run("addToolTileForPod('preview', 'p-web')");
assert.deepEqual(calls, [], "Preview off: a stale Preview entry adds nothing");
sb.state.podPreviewEnabled = true;
run("addToolTileForPod('preview', 'p-web')");
assert.deepEqual(calls, [["preview", "p-web"]]);
calls.length = 0;
run("addToolTileForPod('bogus', 'p-web')");
assert.deepEqual(calls, []);

// The Pod row's menu.
calls.length = 0;
run("openPodMenu(__t, { x: 3, y: 4 })", { __t: trigger("p-web") });
assert.deepEqual(items(calls[0][2]), [
  ["add-tool-tile", "terminal", "p-web"], ["add-tool-tile", "files", "p-web"], ["add-tool-tile", "preview", "p-web"],
  ["new-bot", "", "p-web"], ["pod-settings", "", "p-web"],
]);
assert.equal(JSON.stringify(calls[0][3]), JSON.stringify({ x: 3, y: 4 }), "at the pointer");
calls.length = 0;
run("openPodMenu(__t)", { __t: trigger("p-vault") });
assert.deepEqual(items(calls[0][2]), [["open-unlock-pod", "", "p-vault"], ["pod-settings", "", "p-vault"]], "locked: unlock and settings only");

// Right-click on a Pod row opens it, anchored on the row's ⚙.
const gear = { dataset: { podId: "p-web" } };
const podRow = { querySelector: (s) => (s === ".pod-settings-btn" ? gear : null) };
let prevented = 0;
const ev = (target) => ({ target, clientX: 10, clientY: 20, preventDefault: () => prevented++, stopPropagation: () => {} });
const inRow = { closest: (s) => (s === ".pod-row" ? podRow : null) };
calls.length = 0;
assert.equal(run("handleSidebarRowContextMenu(__e)", { __e: ev(inRow) }), true);
assert.equal(prevented, 1, "no native menu");
assert.equal(calls[0][0], "menu");
assert.equal(calls[0][1], gear, "the ⚙ is the trigger");
assert.equal(JSON.stringify(calls[0][3]), JSON.stringify({ x: 10, y: 20 }));
const bare = { closest: (s) => (s === ".pod-row" ? { querySelector: () => null } : null) };
calls.length = 0;
assert.equal(run("handleSidebarRowContextMenu(__e)", { __e: ev(bare) }), false, "no ⚙ (stale row): no menu");
assert.deepEqual(calls, []);
console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("＋ Tile VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
