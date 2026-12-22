package ui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The header's "Arrange" split button: hidden when fewer than 2 tiles or in
// narrow single-tile mode; shown when >= 2 tiles (wide and tucked); remembers
// the selected algorithm per workspace across reloads and workspace switches;
// clicking the main button applies the workspace's algorithm, and picking from
// the dropdown selects and applies it immediately while marking the selection.
func TestArrangeSplitButtonVM(t *testing.T) {
	appJS, _ := appJSForVM(t)
	for _, want := range []string{
		`case "arrange-tiles":`,
		`case "open-arrange-menu":`,
		`case "select-arrange-algo":`,
		`[data-action='open-arrange-menu']`,
	} {
		if !strings.Contains(appJS, want) {
			t.Errorf("app.js missing %q", want)
		}
	}

	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/styles.css", nil))
	css := rec.Body.String()
	for _, want := range []string{".arrange-split", ".arrange-btn", ".arrange-caret-btn", ".header-tight-1 .arrange-label"} {
		if !strings.Contains(css, want) {
			t.Errorf("styles.css missing %q", want)
		}
	}

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for Arrange VM test")
	}
	script := tileWorkspacesVMHarness + `
fresh();
const A = tab("A", { selectedBotId: "bot-a" });
A.state.arrangeAlgo = "grid";
A.mainRect = { width: 1200, height: 800 };
A.$ = (sel) => (sel === "#main" ? { getBoundingClientRect: () => A.mainRect } : null);
A.menuOpens = [];
A.openContextMenu = (trigger, html) => {
  A.menuOpens.push({ trigger, html });
  A.contextMenu = { trigger, el: { querySelector: () => null } };
};
A.closeContextMenu = () => { A.contextMenu = null; };
A.closeUserMenu = () => {};

// 0 and 1 tile: Arrange control is hidden entirely.
assert.equal(A.run("renderArrangeControl()"), "", "0 tiles: hidden");
grid(A, L("c1", "bot-a"));
assert.equal(A.run("renderArrangeControl()"), "", "1 tile: hidden");

// 2 tiles: Arrange control appears with default Grid tooltip/aria.
grid(A, S("s1", "horizontal", L("c1", "bot-a"), T("t1")));
let html = A.run("renderArrangeControl()");
assert.ok(html.includes('data-action="arrange-tiles"'), "main arrange button");
assert.ok(html.includes('data-action="open-arrange-menu"'), "dropdown trigger");
assert.ok(html.includes('title="Arrange tiles (Grid)"'), "main tooltip names Grid");
assert.ok(html.includes('aria-label="Arrange tiles (Grid)"'), "main aria-label names Grid");
assert.ok(html.includes('title="Choose tile arrangement (current: Grid)"'), "menu tooltip names Grid");
assert.ok(html.includes('aria-haspopup="menu"'), "menu aria-haspopup");

// Narrow mode hides Arrange; tucked mode keeps it so user can re-arrange out of tucked.
A.state.tileMode = "narrow";
A.state.tileCollapsed = true;
assert.equal(A.run("renderArrangeControl()"), "", "narrow: hidden");
A.state.tileMode = "tucked";
A.state.tileCollapsed = true;
assert.ok(A.run("renderArrangeControl()").includes('data-action="arrange-tiles"'), "tucked: shown");
A.state.tileMode = "wide";
A.state.tileCollapsed = false;

// Dropdown menu lists all 4 algorithms in exact order with current selection marked.
const trigger = { dataset: { action: "open-arrange-menu" } };
A.openArrange = () => { A.__t = trigger; A.run("openArrangeMenu(__t)"); };
A.openArrange();
assert.equal(A.menuOpens.length, 1);
const menuHtml = A.menuOpens[0].html;
const menuAlgos = [...menuHtml.matchAll(/data-algo="([^"]+)"/g)].map((m) => m[1]);
assert.deepEqual(menuAlgos, ["grid", "columns", "rows", "main-stack"]);
const checked = [...menuHtml.matchAll(/aria-checked="([^"]+)"[^>]*data-algo="([^"]+)"/g)].map((m) => [m[2], m[1]]);
assert.deepEqual(checked, [["grid", "true"], ["columns", "false"], ["rows", "false"], ["main-stack", "false"]]);

// Picking "rows" selects it, persists it for ws1, and applies it immediately.
const fiveRoot = S(
  "s0", "horizontal",
  S("s1", "vertical", L("c1", "bot-a"), L("c2", "bot-b")),
  S("s2", "horizontal", T("t1", "terminal"), S("s3", "vertical", { type: "leaf", id: "f1", kind: "files", podId: "pod-1", file: { podId: "pod-1", path: "/workspace/a.md" } }, { type: "leaf", id: "w1", kind: "webview", podId: "pod-1", view: "site" }))
);
grid(A, fiveRoot);
A.state.focusedTileId = "c2";
const rendersBefore = A.renders;
A.run('applyArrangeAlgo("rows")');
assert.equal(A.renders, rendersBefore + 1, "rendered main after arrange");
assert.equal(A.state.arrangeAlgo, "rows");
assert.equal(A.state.tileRoot.dir, "vertical", "rows layout applied");
const leavesAfter = A.run("collectTileLeaves(state.tileRoot)");
assert.equal(leavesAfter.length, 5, "all 5 leaves preserved");
assert.deepEqual(leavesAfter.find((l) => l.id === "f1").file, { podId: "pod-1", path: "/workspace/a.md" }, "Files preview path preserved");
assert.equal(leavesAfter.find((l) => l.id === "w1").view, "site", "Webview view preserved");
assert.ok(A.run("renderArrangeControl()").includes('title="Arrange tiles (Rows)"'), "tooltip updated to Rows");

// Main + stack puts focused chat (c2) on the left half and stacks the rest on the right.
A.run('applyArrangeAlgo("main-stack")');
assert.equal(A.state.tileRoot.dir, "horizontal");
assert.equal(A.state.tileRoot.a.id, "c2");
assert.equal(A.run("collectTileLeaves(state.tileRoot.b)").length, 4);

// Per-workspace preference: ws2 starts at default Grid, picks Columns, switching back to ws1 restores Main + stack.
A.run("addTileWorkspaceTab()");
const ws2 = A.run("activeTileWorkspaceId");
assert.equal(A.state.arrangeAlgo, "grid", "new workspace defaults to Grid");
assert.equal(A.run("renderArrangeControl()"), "", "empty new workspace hides Arrange");
grid(A, S("s2a", "vertical", L("c3", "bot-c"), T("t2", "terminal")));
assert.ok(A.run("renderArrangeControl()").includes('title="Arrange tiles (Grid)"'), "ws2 shows Grid");
A.run('applyArrangeAlgo("columns")');
assert.equal(A.state.tileRoot.dir, "horizontal");
assert.equal(A.state.arrangeAlgo, "columns");

// Switch back to ws1: restores Main + stack and updates tooltip & checked menu item.
A.run('switchTileWorkspace("ws1")');
assert.equal(A.state.arrangeAlgo, "main-stack");
assert.ok(A.run("renderArrangeControl()").includes('title="Arrange tiles (Main + stack)"'));
A.menuOpens.length = 0;
A.openArrange();
assert.ok(A.menuOpens[0].html.includes('aria-checked="true" data-action="select-arrange-algo" data-algo="main-stack"'));

// Reload in a fresh tab: each workspace keeps its own saved algorithm.
const R = tab("Reloaded", { before: (sb) => sb.sessionStorageSet("ratchet.activeTileWorkspace", "ws1") });
assert.equal(R.state.arrangeAlgo, "main-stack", "ws1 kept main-stack across reload");
R.run("switchTileWorkspace(" + JSON.stringify(ws2) + ")");
assert.equal(R.state.arrangeAlgo, "columns", "ws2 kept columns across reload");

// Defect 2 check: arranging while viewing a tucked tool tile (state.narrowTileId set)
// leaves the single-tool view via showNarrowChat({ skipRender: true }) so the arranged grid is visible.
A.state.tileMode = "tucked";
A.state.tileCollapsed = true;
A.state.narrowTileId = "f1";
let leftSingleTool = 0;
A.showNarrowChat = (o) => {
  assert.equal(Boolean(o && o.skipRender), true, "uses skipRender before renderMain");
  leftSingleTool++;
  A.state.narrowTileId = "";
};
A.run('applyArrangeAlgo("columns")');
assert.equal(leftSingleTool, 1, "left single-tool tucked view on arrange");
assert.equal(A.state.narrowTileId, "", "narrowTileId cleared so arranged tiles render");

// Arranging arms the app's open-bottom pin on every displayed chat tile (including
// scrolled-up and unfocused ones) while leaving tool tiles untouched.
A.state.tileMode = "wide";
A.state.tileCollapsed = false;
A.state.narrowTileId = "";
const scrollRoot = S(
  "sr1", "horizontal",
  L("c1", "bot-a"),
  S("sr2", "vertical", L("c2", "bot-b"), T("t1", "terminal"))
);
grid(A, scrollRoot);
A.state.focusedTileId = "c1";
const makeScrollBox = (top, height, clientHeight) => ({
  _top: top,
  scrollHeight: height,
  clientHeight,
  isConnected: true,
  get scrollTop() { return this._top; },
  set scrollTop(v) { this._top = Math.max(0, Math.min(Math.max(0, this.scrollHeight - this.clientHeight), v)); },
});
const c1Scroll = makeScrollBox(120, 3000, 600);
const c2Scroll = makeScrollBox(40, 2600, 600);
const t1Scroll = makeScrollBox(250, 2000, 600);
const tileEls = new Map([
  ["c1", { dataset: { tileId: "c1", botId: "bot-a" }, isConnected: true, querySelector: (s) => (s === ".thread-scroll" ? c1Scroll : null) }],
  ["c2", { dataset: { tileId: "c2", botId: "bot-b" }, isConnected: true, querySelector: (s) => (s === ".thread-scroll" ? c2Scroll : null) }],
  ["t1", { dataset: { tileId: "t1", toolKind: "terminal" }, isConnected: true, querySelector: (s) => (s === ".thread-scroll" ? t1Scroll : null) }],
]);
const armed = [];
A.getTileElById = (id) => tileEls.get(id) || null;
A.armOpenBottomPin = (el) => {
  armed.push(el.dataset.tileId);
  const sc = el.querySelector(".thread-scroll");
  if (sc) sc.scrollTop = sc.scrollHeight;
};

A.run('applyArrangeAlgo("columns")');
assert.deepEqual(armed, ["c1", "c2"], "arms open-bottom pin on displayed chat tiles only");
assert.equal(c1Scroll.scrollTop, 2400, "focused scrolled-up chat tile scrolled to bottom");
assert.equal(c2Scroll.scrollTop, 2000, "unfocused scrolled-up chat tile scrolled to bottom");
assert.equal(t1Scroll.scrollTop, 250, "tool tile scroll untouched");

// In tucked mode, only the displayed chat tiles are armed/scrolled to bottom.
armed.length = 0;
A.state.tileMode = "tucked";
A.state.tileCollapsed = true;
c1Scroll.scrollTop = 50;
c2Scroll.scrollTop = 75;
t1Scroll.scrollTop = 250;
A.run('applyArrangeAlgo("rows")');
assert.deepEqual(armed, ["c1", "c2"], "tucked: arms open-bottom pin on displayed chats only");
assert.equal(c1Scroll.scrollTop, 2400, "tucked: displayed chat c1 scrolled to bottom");
assert.equal(c2Scroll.scrollTop, 2000, "tucked: displayed chat c2 scrolled to bottom");
assert.equal(t1Scroll.scrollTop, 250, "tucked: tool tile untouched");
console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+tileWorkspacesVMCode(t))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Arrange VM test failed: %v\n%s", err, out)
	}
	if !strings.HasSuffix(strings.TrimSpace(string(out)), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
