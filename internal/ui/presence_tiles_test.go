package ui

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Presence follows the chat tiles in sight, sent after every draw of the grid
// (renderMain): a tool tile added where it tucks the tools away is shown at
// once (the layout mode is taken before it is shown, even when that add is
// what switches the grid from wide to tucked), and the presence sent then
// lists no chat; Back to the chats lists them again; a tool shown through the
// switcher and a mode change are sent the same way. With the tools tucked
// away the grid draws the chats only (chatOnlyTileTree).
func TestPresenceFollowsShownTilesVM(t *testing.T) {
	_, slice := appJSForVM(t)
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the presence VM test")
	}
	code := strings.Join([]string{
		tilesScriptForVM(t),
		slice("// The grid's layout mode for `root`", "// The focused tile id always names a chat leaf"),
		slice("function sendPresence()", "// Keeps automatic live TTS"),
		slice("// Every change to which chat tiles are in sight", "function renderMainTiles("),
		slice("function placeToolTileBeside(", "// Adds a Files tile for podId"),
	}, "\n")
	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const posts = [];
const bots = [{ id: "b1", pod_id: "p" }, { id: "b2", pod_id: "p" }];
const drawn = [];
const sb = {
  window: { innerWidth: 1200 },
  document: { hidden: false, documentElement: { clientWidth: 0 } },
  sidebarCollapsed: () => false,
  state: { sseClientId: "cl", selectedBotId: "b2", tileRoot: null, focusedTileId: "c2", focusedToolTileId: "", narrowTileId: "", tileMode: "wide", tileCollapsed: false },
  lastPresencePayload: "",
  fetch: (url, init) => { posts.push(JSON.parse(init.body)); return Promise.resolve(); },
  findBot: (id) => bots.find((b) => b.id === id) || null,
  isTaskBot: () => false, findParentBot: () => null,
  findPodForBot: () => ({ id: "p" }), isPodLocked: () => false,
  getTileElById: () => null,
  persistTileLayout() {},
  noteTileLayoutChange() {},
  narrowShownToolLeaf: () => { const l = sb.run("findTileLeafById(state.tileRoot, state.narrowTileId)"); return l && l.kind ? l : null; },
  showNarrowTile: (id) => { sb.state.narrowTileId = id; },
  // The draw itself: takes the layout mode and lays out what is in sight.
  renderMainTiles: () => { sb.run("noteTileLayoutChange(applyTileLayoutMode())"); drawn.push(sb.run("JSON.stringify(collectTileLeaves(getVisibleTileLeaves().length > 1 ? tiledRootNode() : getVisibleTileLeaves()[0]).map((l) => l.id))")); },
};
vm.createContext(sb);
sb.run = (src) => vm.runInContext(src, sb);
sb.run(process.env.SEC_CODE);
// A new tile goes on the anchor's right, as it did before toolTilePlacement
// looked for a place that keeps the grid wide: this test is about presence
// when an add tucks the tools.
sb.run('currentToolTilePlacement = (root, anchor) => ({ anchorId: anchor ? anchor.id : "", zone: "right" })');
const last = () => posts[posts.length - 1];
const chat = (id, botId) => ({ type: "leaf", id, botId, podId: "p" });
sb.state.tileRoot = { type: "split", id: "s", dir: "horizontal", ratio: 0.5, a: chat("c1", "b1"), b: chat("c2", "b2") };

sb.run("renderMain()");
assert.equal(sb.state.tileMode, "wide", "two chats at 1200 with the left sidebar open");
assert.deepEqual(last().visible_bot_ids, ["b1", "b2"]);

// ＋ Tile → Terminal beside the focused chat: 225 px left for it, so the add
// tucks the tools away; the Terminal is shown and no chat is in sight.
const id = sb.run('placeToolTileBeside("c2", "terminal", "p")');
assert.ok(id, "a tile was added");
assert.equal(sb.state.tileMode, "tucked");
assert.equal(sb.state.narrowTileId, id, "the new tile is shown although the grid was wide when it was added");
assert.equal(last().visible_bot_ids, undefined, "presence lists no chat under the tool");
assert.equal(posts.length, 2);

// Back to the chats: both in sight again, laid out without the tool tile.
sb.state.narrowTileId = "";
sb.run("renderMain()");
assert.deepEqual(last().visible_bot_ids, ["b1", "b2"]);
assert.equal(drawn[drawn.length - 1], JSON.stringify(["c1", "c2"]), "the tucked grid draws the chats only");
assert.equal(sb.run("tiledRootNode()").id, "s", "the chats' own split, as it is");

// The switcher picks the tool: presence again.
sb.state.narrowTileId = id;
sb.run("renderMain()");
assert.equal(last().visible_bot_ids, undefined);
sb.state.narrowTileId = "";
sb.run("renderMain()");

// A wider window: the tools show beside the chats; nothing changes in sight,
// so nothing is sent.
const before = posts.length;
sb.window.innerWidth = 2000;
sb.run("renderMain()");
assert.equal(sb.state.tileMode, "wide");
assert.equal(drawn[drawn.length - 1], JSON.stringify(["c1", "c2", id]), "wide: the whole tree");
assert.equal(posts.length, before, "the same chats in sight: no post");

// Presence is sent after the draw, which is where the mode changes: a tool
// shown in a tucked grid, then a resize to a wide window (the draw takes the
// mode, and every tile is in sight): the post lists the chats.
sb.window.innerWidth = 1200;
sb.state.narrowTileId = id;
sb.run("renderMain()");
assert.equal(sb.state.tileMode, "tucked");
assert.equal(last().visible_bot_ids, undefined, "the tool covers the chats");
sb.window.innerWidth = 2000;
sb.run("renderMain()");
assert.equal(sb.state.tileMode, "wide");
assert.deepEqual(last().visible_bot_ids, ["b1", "b2"], "the post follows the draw that went wide");
console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("presence VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
