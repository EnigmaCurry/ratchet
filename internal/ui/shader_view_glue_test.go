package ui

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// A shader_view step in a chat: its head has an Open button (while iframe
// previews are on) naming the view the step declared, and Open focuses that
// view's Webview tile or adds one ("Restore views" for that one view); a
// locked Pod or a bad name opens nothing. Run in a VM with the real functions
// of app.js; every other name is a stand-in.
func TestShaderViewStepOpenVM(t *testing.T) {
	appJS, slice := appJSForVM(t)
	for _, want := range []string{
		`case "shader-view-open-step": {`,
		`openPodViewTile(pod.id, el.dataset.view || "")`,
		`entry.shaderView = shaderViewStepView(name, resultText, status);`,
	} {
		if !strings.Contains(appJS, want) {
			t.Fatalf("app.js lacks %q", want)
		}
	}
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the shader_view step VM test")
	}
	code := strings.Join([]string{
		slice("function renderPairedStepHeader(e) {", "function renderPairedStepBody(e) {"),
		slice("function openPodViewTile(podId, viewName) {", "function podViewsDotTitle(n) {"),
	}, "\n")
	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const calls = [];
let iframe = true, existing = null;
const base = {
  state: { pods: [{ id: "p1" }, { id: "p2", locked: true }], tileRoot: { type: "leaf", id: "c1", kind: "chat" }, focusedToolTileId: "", focusedTileId: "c1", tileCollapsed: false },
  podPreviewIframeAllowed: () => iframe,
  isAnyPodPreviewEnabled: () => false,
  isPodLocked: (p) => Boolean(p && p.locked),
  isValidViewName: (n) => /^[a-z0-9][a-z0-9_-]{0,31}$/.test(n),
  findWebviewTileLeaf: (root, podId, view) => existing,
  missingViewNames: (root, podId, names) => names,
  missingPodViewNames: () => { calls.push("missingPodViewNames"); return []; },
  findTileLeafById: (root, id) => (root && root.id === id ? root : null),
  collectTileLeaves: (root) => (root ? [root] : []),
  getTileElById: () => null,
  sidebarCollapsed: () => false,
  tileGridHeightPx: () => 800, TILE_GRID_CHROME_PX: 0,
  restoreViewsPlacement: (root, anchorId, podId, names) => ({ anchorId, zone: "right", box: null }),
  restoreViewTiles: (root, anchorId, podId, names) => { calls.push("restore:" + podId + ":" + names.join(",") + "@" + anchorId); return { root: { type: "leaf", id: "w1" }, added: ["w1"], changed: true }; },
  focusTile: (id) => calls.push("focus:" + id),
  showNarrowTile: (id) => calls.push("narrow:" + id),
  persistTileLayout: () => calls.push("persist"),
  noteTileLayoutChange: () => {}, applyTileLayoutMode: () => {}, renderMain: () => calls.push("render"),
  esc: (s) => String(s), escAttr: (s) => String(s), toolIcon: () => "🎨",
  window: { innerWidth: 1200 }, document: { documentElement: { clientWidth: 1200 } },
  JSON, Map, Set, Array, Object, String, Boolean, Number, Math, console,
};
const ctx = vm.createContext(new Proxy(base, {
  has: () => true,
  get: (t, k) => (k in t ? t[k] : typeof k === "string" && !(k in globalThis) ? () => [] : globalThis[k]),
  set: (t, k, v) => { t[k] = v; return true; },
}));
vm.runInContext(process.env.SEC_CODE, ctx);
const run = (s) => vm.runInContext(s, ctx);
const head = run("renderPairedStepHeader");

const step = { kind: "tool", index: 3, toolName: "shader_view", summary: "shader_view — wave.frag", status: "done", shaderView: "shader-wave" };
assert.ok(head(step).includes('data-action="shader-view-open-step" data-view="shader-wave"'), head(step));
assert.ok(!head({ ...step, shaderView: "" }).includes("shader-view-open-step"), "no view, no Open");
iframe = false;
assert.ok(!head(step).includes("shader-view-open-step"), "no iframe previews here, no Open");
iframe = true;

const open = run("openPodViewTile");
open("p1", "shader-wave");
assert.deepEqual(calls, ["restore:p1:shader-wave@c1", "persist", "render"]);
assert.equal(base.state.focusedToolTileId, "w1");
assert.ok(!calls.includes("missingPodViewNames"), "only the step's view, not every configured one");

calls.length = 0;
existing = { id: "w9" };
open("p1", "shader-wave");
assert.deepEqual(calls, ["focus:w9"], "a tile already there is focused");
base.state.tileCollapsed = true;
calls.length = 0;
open("p1", "shader-wave");
assert.deepEqual(calls, ["narrow:w9"], "on a narrow screen it is shown");
base.state.tileCollapsed = false;
existing = null;

calls.length = 0;
open("p2", "shader-wave");
open("p1", "Bad Name");
open("nope", "shader-wave");
assert.deepEqual(calls, [], "a locked Pod, a bad name or no Pod opens nothing");
console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("shader_view step VM test failed: %v\n%s", err, out)
	}
	if !strings.HasSuffix(strings.TrimSpace(string(out)), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
