package ui

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Where a bot's show_file / show_preview lands: the Pod's tile of that kind
// when it has one (Files: the focused tile, else pinned, else following) and
// the bot's chat is on screen;
// else a new tile pinned to the Pod beside the bot's chat tile when that chat
// is on screen (no keyboard focus taken, a narrow window not switched);
// else a dot on the bot (title bar, narrow header, sidebar row) whose click
// adds and loads the tile and brings it into view. A bot whose chat is not on
// screen changes nothing on screen, not even the Pod's own tile. A tile loaded
// or added out of sight on a narrow window gets the dot too.
func TestBotShowRuleVM(t *testing.T) {
	appJS, slice := appJSForVM(t)
	for _, want := range []string{
		`case "open-bot-tool-dot":`,
		`openBotToolDot(el.dataset.botId);`,
		`routeBotShow("preview", podId, botId, p);`,
		`${botToolDotHTML(bot, "tile-tool-dot")}`,
		`${renderStatePill(s, bot)}${botToolDotHTML(bot, "header-tool-dot")}`,
		`${locked ? "" : botToolDotHTML(bot, "row-tool-dot")}`,
		`${locked ? "" : botToolDotHTML(task, "row-tool-dot")}`,
	} {
		if !strings.Contains(appJS, want) {
			t.Errorf("app.js missing %q", want)
		}
	}
	prev := slice("function handleShowPreviewEvent(ev) {", "// Loads a show_preview payload")
	if strings.Contains(prev, "selectedPod") || strings.Contains(prev, "selPod") {
		t.Error("show_preview must route by the event's Pod, not the selected one")
	}
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the show rule VM test")
	}
	code := strings.Join([]string{
		tilesScriptForVM(t),
		slice("const ESC_MAP =", "function num("),
		slice("const mobileBackStack = [];", "function sidebarCollapsed()"),
		slice("function getVisibleTileLeaves()", "// The focused tile id always names a chat leaf"),
		slice("// The Pod a tool tile with `follow` shows", "// Re-points tool tiles that follow"),
		slice("// `opts.show === false` leaves", "// Adds a Files tile for podId to the grid"),
		slice("function focusToolTile(tileId)", "// ---- Narrow windows and phones"),
		slice("// The tool tile a narrow window shows now", "const TOOL_TILE_SWITCHER_ICONS"),
		slice("function filesTilesOfPod(podId)", "// Opens a file or folder in a Files tile"),
		slice("// The Pod's Preview tile (\"\" when it has none)", "// Adds a Preview tile for podId to the grid"),
		slice("function handleShowFileEvent(ev) {", "// ---------------------------------------------------------------------------\n// Workspace drag-out"),
	}, "\n")
	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const calls = [];
const pods = [{ id: "p1", slug: "web" }, { id: "p2", slug: "infra" }, { id: "p3", slug: "vault", locked: true }];
const bots = [
  { id: "b1", name: "Ada", pod_id: "p1" },
  { id: "b2", name: "Bob", pod_id: "p2" },
  { id: "b3", name: "Cy", pod_id: "p2" },
  { id: "b4", name: "Di", pod_id: "p3" },
];
const filesViews = new Map();
const sb = {
  queueMicrotask: (fn) => fn(),
  history: { pushState: () => {}, replaceState: () => {}, go: () => {} },
  location: { href: "http://x/", hash: "" },
  document: { hidden: false },
  POD_PREVIEW_SIDEBAR_VIEW: "sidebar",
  podPreviewCtrls: new Map(),
  podPreviewClaims: new Map(),
  podPreviewShowInFlight: false,
  state: {
    pods, bots, tileCollapsed: false, narrowTileId: "", focusedToolTileId: "", focusedTileId: "c1",
    selectedBotId: "b1", botToolDots: new Map(), unreadCountByBot: new Map(),
    tileRoot: { type: "split", id: "s1", dir: "horizontal", ratio: 0.5,
      a: { type: "leaf", id: "c1", botId: "b1", podId: "p1" },
      b: { type: "leaf", id: "c2", botId: "b2", podId: "p2" } },
  },
  __collapsed: false,
  computeChatTilingCollapsed: () => sb.__collapsed,
  applyTileLayoutMode: () => { const prev = { collapsed: sb.state.tileCollapsed }; sb.state.tileCollapsed = Boolean(sb.__collapsed); sb.state.tileMode = sb.state.tileCollapsed ? "narrow" : "wide"; return prev; },
  selectedPod: () => pods.find((p) => p.id === (bots.find((b) => b.id === sb.state.selectedBotId) || {}).pod_id) || null,
  findBot: (id) => bots.find((b) => b.id === id) || null,
  findParentBot: () => null,
  findPodForBot: (id) => pods.find((p) => p.id === (bots.find((b) => b.id === id) || {}).pod_id) || null,
  isTaskBot: () => false,
  botLabel: (b) => b.name,
  isPodLocked: (p) => Boolean(p && p.locked),
  openUnlockPodModal: (id) => calls.push(["unlock", id]),
  normalizeAnchorInput: (a) => a,
  // Where a new tool tile goes (app.js reads the window there): beside the anchor, on its right.
  currentToolTilePlacement: (root, anchor) => ({ anchorId: anchor ? anchor.id : "", zone: "right" }),
  getTileElById: () => null,
  persistTileLayout: () => {},
  renderMain: () => calls.push(["renderMain", sb.podPreviewShowInFlight]),
  renderSidebar: () => calls.push(["renderSidebar"]),
  renderHeader: () => {},
  updateThreadHead: (b) => calls.push(["threadHead", b.id]),
  sendPresence: () => {},
  syncTileFocusClasses: () => {},
  focusTile: () => {},
  getFilesView: (viewId, podId) => {
    const k = viewId + "|" + podId;
    if (!filesViews.has(k)) filesViews.set(k, { viewId, podId });
    return filesViews.get(k);
  },
  openWorkspaceTarget: (podId, path, o) => calls.push(["open", podId, path, o.view.viewId, o.startLine, o.reveal || false]),
  // As in the app: only a Preview tile in the page (on screen) shows a Pod.
  podPreviewOwnerView: (podId) => {
    const onScreen = new Set(sb.getVisibleTileLeaves().map((l) => l.id));
    const c = sb.podPreviewClaims.get(podId);
    if (c && onScreen.has(c) && sb.findTileLeafById(sb.state.tileRoot, c)) return c;
    const l = sb.collectToolTileLeaves(sb.state.tileRoot, "preview").find((x) => onScreen.has(x.id) && sb.toolTilePodId(x) === podId);
    return l ? l.id : "";
  },
  applyShowPreviewPayload: (pv, podId, p) => calls.push(["preview", pv.id, podId, p.port]),
};
vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
const run = (expr) => vm.runInContext(expr, sb);
const leaves = (kind) => run("collectToolTileLeaves(state.tileRoot" + (kind ? ', "' + kind + '"' : "") + ")").map((l) => l.id + ":" + l.podId + ":" + Boolean(l.follow));
const opens = () => calls.filter((c) => c[0] === "open");
const dot = (id) => { const d = sb.state.botToolDots.get(id); return d ? [d.kind, d.podId, d.tileId].join(":") : null; };
const showFile = (botId, podId, path) => run("handleShowFileEvent")({ type: "show_file", bot_id: botId, pod_id: podId, payload: { path, line: 7 } });

// 1. No Files tile; the bot's chat is on screen: a pinned tile beside it.
showFile("b1", "p1", "/workspace/a.go");
let fl = leaves("files");
assert.equal(fl.length, 1);
assert.match(fl[0], /:p1:false$/, "pinned to the bot's Pod");
const f1 = fl[0].split(":")[0];
assert.deepEqual(opens()[0], ["open", "p1", "/workspace/a.go", f1, 7, false], "the file goes to the new tile");
assert.equal(sb.state.focusedToolTileId, "", "a bot does not take the keyboard focus");
assert.equal(sb.state.focusedTileId, "c1");
assert.equal(dot("b1"), null, "the tile is on screen: no dot");

// 2. The Pod's tile is used again.
calls.length = 0;
showFile("b1", "p1", "/workspace/b.go");
assert.equal(leaves("files").length, 1);
assert.equal(opens()[0][3], f1);

// 3. Deterministic pick: the focused tile, else pinned, else following.
sb.state.tileRoot = { type: "split", id: "sx", dir: "vertical", ratio: 0.5, a: sb.state.tileRoot,
  b: { type: "leaf", id: "fol", kind: "files", podId: "p1", follow: true } };
calls.length = 0;
showFile("b1", "p1", "/workspace/c.go");
assert.equal(opens()[0][3], f1, "pinned beats following");
sb.state.focusedToolTileId = "fol";
calls.length = 0;
showFile("b1", "p1", "/workspace/d.go");
assert.equal(opens()[0][3], "fol", "the focused tile comes first");
sb.state.focusedToolTileId = "";

// 4. The bot's chat is not on screen: even the Pod's own tile is left as it
// is (nothing navigates), and a dot waits; its click loads the Pod's tile.
const before4 = JSON.stringify(sb.state.tileRoot);
calls.length = 0;
showFile("b3", "p1", "/workspace/e.go");
assert.equal(opens().length, 0, "the Pod's Files tile does not navigate");
assert.equal(JSON.stringify(sb.state.tileRoot), before4, "no tile added");
assert.equal(dot("b3"), "files:p1:");
calls.length = 0;
run('openBotToolDot("b3")');
assert.equal(opens()[0][3], f1, "the click loads the Pod's tile");
assert.equal(leaves("files").length, 2, "and adds none");
sb.state.focusedToolTileId = "";

// 5. No tile for the Pod, the bot not on screen: nothing moves, a dot.
const before = JSON.stringify(sb.state.tileRoot);
calls.length = 0;
showFile("b3", "p2", "/workspace/x.go");
assert.equal(JSON.stringify(sb.state.tileRoot), before, "the grid is unchanged");
assert.equal(opens().length, 0);
assert.equal(dot("b3"), "files:p2:");
assert.ok(calls.some((c) => c[0] === "renderSidebar") && calls.some((c) => c[0] === "threadHead" && c[1] === "b3"), "the row and title bar redraw");
const html = run('botToolDotHTML(findBot("b3"), "row-tool-dot")');
assert.match(html, /class="bot-tool-dot row-tool-dot" data-action="open-bot-tool-dot" data-bot-id="b3"/);
assert.match(html, /Cy showed a file: open it/);
assert.equal(run('botToolDotHTML(findBot("b1"))'), "", "no dot, no button");
// Its click adds the tile (beside the focused tile: b3 has no chat tile), loads it and focuses it.
calls.length = 0;
run('openBotToolDot("b3")');
const p2f = leaves("files").find((l) => l.includes(":p2:"));
assert.ok(p2f && p2f.endsWith(":false"), "a pinned p2 tile: " + leaves("files"));
const p2id = p2f.split(":")[0];
assert.deepEqual(opens()[0].slice(0, 4), ["open", "p2", "/workspace/x.go", p2id]);
assert.equal(sb.state.focusedToolTileId, p2id, "the clicked tile comes into view with the focus");
assert.equal(dot("b3"), null, "the dot is gone");
run('openBotToolDot("b3")'); // a second click is a no-op
assert.equal(leaves("files").filter((l) => l.includes(":p2:")).length, 1);

// 6. A locked Pod's show does nothing.
calls.length = 0;
showFile("b4", "p3", "/workspace/s");
assert.equal(opens().length, 0);
assert.equal(dot("b4"), null);
// A dot left from before its Pod was locked asks to unlock, adds no tile.
sb.state.botToolDots.set("b4", { kind: "files", podId: "p3", tileId: "", path: "/workspace/s" });
calls.length = 0;
run('openBotToolDot("b4")');
assert.deepEqual(calls.filter((c) => c[0] === "unlock"), [["unlock", "p3"]]);
assert.equal(leaves("files").filter((l) => l.includes(":p3:")).length, 0, "no tile for a locked Pod");
assert.equal(opens().length, 0);

// 7. Preview: an existing tile takes it; else a new one beside the chat,
// claimed, placed under the show flag (no auto-load of the old port).
sb.state.focusedToolTileId = "";
calls.length = 0;
run("routeBotShow")("preview", "p2", "b2", { port: 5173 });
const pv = leaves("preview");
assert.equal(pv.length, 1);
const pvId = pv[0].split(":")[0];
assert.match(pv[0], /:p2:false$/);
assert.equal(sb.podPreviewClaims.get("p2"), pvId, "the new tile takes the Pod's preview");
assert.ok(calls.some((c) => c[0] === "renderMain" && c[1] === true), "placed with the show flag up");
assert.equal(sb.podPreviewShowInFlight, false);
// Its controller is mounted by renderMain in the app; here, give it one.
sb.podPreviewCtrls.set(pvId, { id: pvId });
calls.length = 0;
run("routeBotShow")("preview", "p2", "b2", { port: 8080 });
assert.deepEqual(calls.filter((c) => c[0] === "preview"), [["preview", pvId, "p2", 8080]]);
assert.equal(leaves("preview").length, 1, "the Pod's tile is reused");

// 8. Narrow: the shown chat's bot gets a tile added out of sight and a dot;
// the dot's click shows it (with a Back layer).
sb.__collapsed = true;
sb.state.tileCollapsed = true;
sb.state.tileRoot = { type: "leaf", id: "c1", botId: "b1", podId: "p1" };
sb.state.focusedTileId = "c1";
sb.state.botToolDots.clear();
calls.length = 0;
showFile("b1", "p1", "/workspace/n.go");
const nf = leaves("files");
assert.equal(nf.length, 1);
const nid = nf[0].split(":")[0];
assert.equal(sb.state.narrowTileId, "", "a narrow window stays on the chat");
assert.equal(dot("b1"), "files:p1:" + nid, "the dot points at the new tile");
run('openBotToolDot("b1")');
assert.equal(sb.state.narrowTileId, nid);
assert.deepEqual([...run("mobileBackStack")], ["tile"]);
assert.equal(opens().length, 1, "the loaded tile is not loaded again");
// While a tool is shown the bot's chat is not on screen: a new Pod gets a dot only.
calls.length = 0;
showFile("b1", "p2", "/workspace/m.go");
assert.equal(leaves("files").length, 1, "no tile added");
assert.equal(dot("b1"), "files:p2:");
// Even a shown tile of the Pod is left as it is: the bot's chat is covered.
sb.state.botToolDots.clear();
calls.length = 0;
showFile("b1", "p1", "/workspace/o.go");
assert.equal(opens().length, 0, "the shown tile does not navigate");
assert.equal(dot("b1"), "files:p1:");
// Back on the chat, the Pod's tile is loaded out of sight: a dot points at it.
run("showNarrowChat()");
calls.length = 0;
showFile("b1", "p1", "/workspace/q.go");
assert.equal(opens()[0][3], nid, "the Pod's tile is loaded");
assert.equal(dot("b1"), "files:p1:" + nid);
assert.equal(sb.state.narrowTileId, "");

// 9. Narrow, Preview: the Pod's Preview tile is out of sight. No second tile
// is added; it is not loaded while hidden; the dot shows it, then loads it once.
sb.state.botToolDots.clear();
sb.state.tileRoot = { type: "split", id: "sn", dir: "vertical", ratio: 0.5,
  a: { type: "leaf", id: "c1", botId: "b1", podId: "p1" },
  b: { type: "leaf", id: "pvn", kind: "preview", podId: "p1" } };
sb.podPreviewClaims.clear();
sb.podPreviewCtrls.set("pvn", { id: "pvn" });
calls.length = 0;
run("routeBotShow")("preview", "p1", "b1", { port: 3001 });
assert.equal(leaves("preview").length, 1, "no second Preview tile for the Pod");
assert.ok(!calls.some((c) => c[0] === "renderMain"), "the existing tile is used, nothing is placed");
assert.equal(calls.filter((c) => c[0] === "preview").length, 0, "a hidden Preview tile is not loaded");
assert.equal(dot("b1"), "preview:p1:pvn");
assert.equal(sb.state.narrowTileId, "");
run('openBotToolDot("b1")');
assert.equal(sb.state.narrowTileId, "pvn", "the dot shows the Preview tile");
assert.deepEqual(calls.filter((c) => c[0] === "preview"), [["preview", "pvn", "p1", 3001]], "then loads the show into it, once");
console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("show rule VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
