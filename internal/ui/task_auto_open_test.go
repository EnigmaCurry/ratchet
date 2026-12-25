package ui

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Verifies the auto-open rule for bot-started tasks, idempotency across SSE
// replays/workspaces, non-hijacking in narrow mode, leaving a manually-opened
// one-off task tile open on bot_updated close, and the minimal mode pill in
// task tile headers.
func TestTaskAutoOpenAndModePillVM(t *testing.T) {
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for task auto-open VM test")
	}

	_, slice := appJSForVM(t)
	code := strings.Join([]string{
		tilesScriptForVM(t),
		slice("const ESC_MAP =", "function num("),
		slice("function isTaskBot(b)", "function nestedTasks("),
		slice("function taskTitle(t)", "function selectedBot()"),
		slice("function getVisibleTileLeaves()", "// The focused tile id always names a chat leaf"),
		slice("function upsertBotOrTaskInPods(", "async function createTaskForBot("),
		slice("function taskMetadataFromRecord(", "// Merge a task metadata edit"),
		slice("function taskStatusPillHTML(", "function botStateLabel("),
		slice("function chatTitleTooltip(", "function createTileShellEl("),
		slice("// Opens a chat tile beside its parent", "function handleBotDeleted(ev)"),
	}, "\n")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

const pods = [
  {
    id: "p1",
    slug: "dev",
    display_name: "dev",
    bots: [
      { id: "b1", pod_id: "p1", name: "coder", display_name: "Coder", kind: "bot", tasks: [] },
      { id: "b2", pod_id: "p1", name: "ops", display_name: "Ops", kind: "bot", tasks: [] },
    ],
  },
];
const allBots = () => {
  const out = [];
  for (const p of pods) {
    for (const b of p.bots) {
      out.push(b);
      for (const tk of b.tasks || []) out.push(tk);
    }
  }
  return out;
};

const calls = [];
const threads = new Map();
const tileHeadUpdates = [];
const mountedTiles = new Map();

let activeTileWorkspaceId = "ws1";
let otherWorkspaces = [];
let maximizedLeaf = null;
let shownToolLeaf = null;

const sb = {
  console,
  POD_LOCKED_EMOJI: "L",
  state: {
    pods,
    tileRoot: { type: "leaf", id: "leaf-b1", botId: "b1", podId: "p1" },
    focusedTileId: "leaf-b1",
    focusedToolTileId: "",
    selectedBotId: "b1",
    narrowTileId: "",
    tileCollapsed: false,
    tileMode: "wide",
    userMenuOpen: false,
    mountedBotId: "b1",
  },
  get activeTileWorkspaceId() { return activeTileWorkspaceId; },
  maximizedTileLeaf: () => maximizedLeaf,
  isAnyTileMaximized: () => Boolean(maximizedLeaf),
  currentTileWorkspaces: () => ({
    v: 1,
    workspaces: [
      { id: activeTileWorkspaceId, name: "Main", tileRoot: sb.state.tileRoot, focusedTileId: sb.state.focusedTileId },
      ...otherWorkspaces,
    ],
    closed: [],
  }),
  findBot: (id) => allBots().find((b) => b.id === id) || null,
  findParentBot: (id) => {
    const t = allBots().find((b) => b.id === id);
    return t && t.parent_bot_id ? allBots().find((b) => b.id === t.parent_bot_id) || null : null;
  },
  findPodForBot: (id) => {
    const b = allBots().find((x) => x.id === id);
    return b ? pods.find((p) => p.id === b.pod_id) || null : null;
  },
  isPodLocked: (p) => Boolean(p && p.locked),
  applyBotState: () => {},
  botStateOf: () => ({ state: "sleeping" }),
  isBotActive: () => false,
  renderStatePill: () => "",
  chatStatusDotHTML: () => "",
  botToolDotHTML: () => "",
  contextPieHTML: () => "",
  getThread: (id) => {
    if (!threads.has(id)) threads.set(id, { messages: [], loaded: false, loading: false });
    return threads.get(id);
  },
  loadThread: (id, opts) => calls.push(["loadThread", id, opts]),
  persistTileLayout: () => calls.push(["persist"]),
  renderMain: (opts) => calls.push(["renderMain", opts]),
  renderSidebar: () => calls.push(["renderSidebar"]),
  renderHeader: () => calls.push(["renderHeader"]),
  refreshOpenPodBotsPane: () => {},
  sendPresence: () => calls.push(["sendPresence"]),
  narrowShownToolLeaf: () => shownToolLeaf,
  getTileElById: (id) => mountedTiles.get(id) || null,
  findTileElForBot: (botId) => {
    const l = sb.findTileLeafByBotId(sb.state.tileRoot, botId);
    return l ? mountedTiles.get(l.id) || null : null;
  },
  reconcileMountedTileEl: (el, leaf) => calls.push(["reconcile", leaf.botId]),
  syncSinglePaneLegacyIds: () => {},
  syncFocusedSelectionFromTileTree: () => {},
  syncWorkspacePane: () => {},
  updateComposerSettingsMenu: () => {},
  updateTileHeadEl: (_el, leaf, bot, pod) => {
    const html = sb.renderTileHeadHTML(leaf, bot, pod);
    tileHeadUpdates.push({ botId: bot.id, html });
  },
  updateTileBanner: () => {},
  updateTileTimeline: () => {},
  refreshTaskTileHeadsOfParent: () => {},
  deselectArchivedOrRemovedBot: () => {},
  deselectChildTaskIfParentArchived: () => {},
};

sb.followOpenBotDialog = () => {};
vm.createContext(sb);
vm.runInContext(require("node:fs").readFileSync("../../web/settings-form.js", "utf8").replace(/^export /gm, ""), sb);
vm.runInContext(process.env.SEC_CODE, sb);

const chatIds = () => Array.from(sb.collectChatTileLeaves(sb.state.tileRoot), (l) => l.botId);

// 1. Bot-started open-ended task with parent in current workspace auto-opens
// beside parent (parent left, task right) without stealing focus.
calls.length = 0;
sb.handleBotCreated({
  type: "bot_created",
  pod_id: "p1",
  bot_id: "t-open-1",
  payload: {
    id: "t-open-1",
    pod_id: "p1",
    kind: "task",
    parent_bot_id: "b1",
    task_seq: 1,
    task_title: "Build dashboard",
    task_origin: "bot",
    task_mode: "open_ended",
    task_status: "open",
  },
});
assert.deepEqual(chatIds(), ["b1", "t-open-1"], "open_ended task must auto-open beside parent");
assert.equal(sb.state.tileRoot.type, "split");
assert.equal(sb.state.tileRoot.dir, "horizontal");
assert.equal(sb.state.tileRoot.a.botId, "b1", "parent stays on left");
assert.equal(sb.state.tileRoot.b.botId, "t-open-1", "task opens on right");
assert.equal(sb.state.focusedTileId, "leaf-b1", "must not steal focusedTileId");
assert.equal(sb.state.selectedBotId, "b1", "must not steal selectedBotId");
assert.equal(sb.state.focusedToolTileId, "", "must not touch focusedToolTileId");
assert.ok(calls.some((c) => c[0] === "persist"), "must persist tile layout");
assert.ok(calls.some((c) => c[0] === "renderMain"), "must render main");
assert.ok(calls.some((c) => c[0] === "loadThread" && c[1] === "t-open-1"), "must load task thread when visible");

// 2. Idempotency: replaying bot_created does NOT duplicate the tile.
calls.length = 0;
sb.handleBotCreated({
  type: "bot_created",
  pod_id: "p1",
  bot_id: "t-open-1",
  payload: {
    id: "t-open-1",
    pod_id: "p1",
    kind: "task",
    parent_bot_id: "b1",
    task_seq: 1,
    task_title: "Build dashboard",
    task_origin: "bot",
    task_mode: "open_ended",
    task_status: "open",
  },
});
assert.deepEqual(chatIds(), ["b1", "t-open-1"], "replayed bot_created must be idempotent");
assert.ok(!calls.some((c) => c[0] === "renderMain"), "replay must not re-split or re-render topology");

// 3. One-off bot-started task does NOT auto-open even with parent in current workspace.
calls.length = 0;
sb.handleBotCreated({
  type: "bot_created",
  pod_id: "p1",
  bot_id: "t-oneoff-1",
  payload: {
    id: "t-oneoff-1",
    pod_id: "p1",
    kind: "task",
    parent_bot_id: "b1",
    task_seq: 2,
    task_title: "Install jq",
    task_origin: "bot",
    task_mode: "one_off",
    task_status: "open",
  },
});
assert.deepEqual(chatIds(), ["b1", "t-open-1"], "one_off task must never auto-open");
assert.ok(sb.findBot("t-oneoff-1"), "one_off task must still be upserted for sidebar");
assert.ok(calls.some((c) => c[0] === "renderSidebar"), "sidebar must still update");

// 4. User-origin open-ended task does NOT auto-open on SSE (preserves existing behavior).
calls.length = 0;
sb.handleBotCreated({
  type: "bot_created",
  pod_id: "p1",
  bot_id: "t-user-1",
  payload: {
    id: "t-user-1",
    pod_id: "p1",
    kind: "task",
    parent_bot_id: "b1",
    task_seq: 3,
    task_title: "User chat",
    task_origin: "user",
    task_mode: "open_ended",
    task_status: "open",
  },
});
assert.deepEqual(chatIds(), ["b1", "t-open-1"], "user-origin task must not auto-open via bot_created");

// 5. Open-ended bot-started task whose parent is in ANOTHER workspace does NOT open here.
otherWorkspaces = [
  { id: "ws2", name: "Ops", tileRoot: { type: "leaf", id: "leaf-b2", botId: "b2", podId: "p1" }, focusedTileId: "leaf-b2" },
];
calls.length = 0;
sb.handleBotCreated({
  type: "bot_created",
  pod_id: "p1",
  bot_id: "t-other-ws",
  payload: {
    id: "t-other-ws",
    pod_id: "p1",
    kind: "task",
    parent_bot_id: "b2",
    task_seq: 1,
    task_title: "Infra audit",
    task_origin: "bot",
    task_mode: "open_ended",
    task_status: "open",
  },
});
assert.deepEqual(chatIds(), ["b1", "t-open-1"], "must not open when parent is in another workspace");
assert.equal(activeTileWorkspaceId, "ws1", "must not switch workspaces");

// 6. Task already open in another workspace (e.g. dragged away, then SSE replays):
// must not re-open a duplicate in current workspace.
otherWorkspaces = [
  { id: "ws2", name: "Moved", tileRoot: { type: "leaf", id: "leaf-moved", botId: "t-moved", podId: "p1" }, focusedTileId: "leaf-moved" },
];
calls.length = 0;
sb.handleBotCreated({
  type: "bot_created",
  pod_id: "p1",
  bot_id: "t-moved",
  payload: {
    id: "t-moved",
    pod_id: "p1",
    kind: "task",
    parent_bot_id: "b1",
    task_seq: 4,
    task_title: "Moved task",
    task_origin: "bot",
    task_mode: "open_ended",
    task_status: "open",
  },
});
assert.deepEqual(chatIds(), ["b1", "t-open-1"], "must not duplicate a task already open in another workspace");
otherWorkspaces = [];

// 7. Narrow single-tile layout: do not navigate away or split the tree.
sb.state.tileCollapsed = true;
sb.state.tileMode = "narrow";
calls.length = 0;
sb.handleBotCreated({
  type: "bot_created",
  pod_id: "p1",
  bot_id: "t-narrow",
  payload: {
    id: "t-narrow",
    pod_id: "p1",
    kind: "task",
    parent_bot_id: "b1",
    task_seq: 5,
    task_title: "Narrow task",
    task_origin: "bot",
    task_mode: "open_ended",
    task_status: "open",
  },
});
assert.deepEqual(chatIds(), ["b1", "t-open-1"], "narrow single-tile layout must not auto-open or navigate away");
assert.equal(sb.state.focusedTileId, "leaf-b1");
assert.equal(sb.state.selectedBotId, "b1");

// 7b. Maximized tile: do NOT auto-open (no home layout mutation, no render),
// even when the parent tile itself is the maximized tile.
sb.state.tileCollapsed = false;
sb.state.tileMode = "wide";
maximizedLeaf = sb.findTileLeafByBotId(sb.state.tileRoot, "b1");
const rootBeforeMax = JSON.stringify(sb.state.tileRoot);
calls.length = 0;
sb.handleBotCreated({
  type: "bot_created",
  pod_id: "p1",
  bot_id: "t-while-max",
  payload: {
    id: "t-while-max",
    pod_id: "p1",
    kind: "task",
    parent_bot_id: "b1",
    task_seq: 6,
    task_title: "While maximized",
    task_origin: "bot",
    task_mode: "open_ended",
    task_status: "open",
  },
});
assert.equal(JSON.stringify(sb.state.tileRoot), rootBeforeMax, "maximized state must not mutate home layout");
assert.ok(!calls.some((c) => c[0] === "renderMain"), "maximized state must not trigger renderMain");
assert.ok(sb.findBot("t-while-max"), "task still upserted for sidebar");
maximizedLeaf = null;

// 7c. Tucked mode while user is viewing a picked tool tile (parent hidden):
// must NOT auto-open behind the tool tile.
sb.state.tileCollapsed = true;
sb.state.tileMode = "tucked";
shownToolLeaf = { type: "leaf", id: "leaf-term", kind: "terminal", podId: "p1" };
const rootBeforeToolCover = JSON.stringify(sb.state.tileRoot);
calls.length = 0;
sb.handleBotCreated({
  type: "bot_created",
  pod_id: "p1",
  bot_id: "t-tool-cover",
  payload: {
    id: "t-tool-cover",
    pod_id: "p1",
    kind: "task",
    parent_bot_id: "b1",
    task_seq: 7,
    task_title: "Under tool cover",
    task_origin: "bot",
    task_mode: "open_ended",
    task_status: "open",
  },
});
assert.equal(JSON.stringify(sb.state.tileRoot), rootBeforeToolCover, "hidden parent behind picked tool tile must not auto-open");
shownToolLeaf = null;

// 7d. Width floor: in a 1020x800 viewport with 2 chats already side by side
// (363px each), auto-opening a 3rd chat under b1 splits vertically ("bottom")
// rather than squeezing b1 to 179px.
sb.state.tileCollapsed = false;
sb.state.tileMode = "wide";
sb.window = { innerWidth: 1020, innerHeight: 800 };
sb.sidebarCollapsed = () => false;
calls.length = 0;
sb.handleBotCreated({
  type: "bot_created",
  pod_id: "p1",
  bot_id: "t-floor-check",
  payload: {
    id: "t-floor-check",
    pod_id: "p1",
    kind: "task",
    parent_bot_id: "b1",
    task_seq: 8,
    task_title: "Floor check",
    task_origin: "bot",
    task_mode: "open_ended",
    task_status: "open",
  },
});
assert.equal(sb.state.tileRoot.a.type, "split", "parent side should split");
assert.equal(sb.state.tileRoot.a.dir, "vertical", "must split vertically (bottom) to avoid 179px horizontal squeeze");
assert.equal(sb.state.tileRoot.a.a.botId, "b1");
assert.equal(sb.state.tileRoot.a.b.botId, "t-floor-check");
delete sb.window;

// 8. Tile header mode pill & bot_updated leaving a manually opened one-off tile open.
sb.state.tileCollapsed = false;
sb.state.tileMode = "wide";
const openTask = sb.findBot("t-open-1");
const openHead = sb.renderTileHeadHTML({ id: "l-open", botId: "t-open-1" }, openTask, pods[0]);
assert.match(openHead, />Open-ended</, "open open_ended task header should show Open-ended pill");

const oneOffTask = sb.findBot("t-oneoff-1");
const oneOffLeaf = { type: "leaf", id: "leaf-oneoff", botId: "t-oneoff-1", podId: "p1" };
sb.state.tileRoot = {
  type: "split", id: "s-manual", dir: "horizontal", ratio: 0.5,
  a: sb.state.tileRoot, b: oneOffLeaf,
};
mountedTiles.set(oneOffLeaf.id, { dataset: { tileId: oneOffLeaf.id }, querySelector: () => null });
const oneOffOpenHead = sb.renderTileHeadHTML(oneOffLeaf, oneOffTask, pods[0]);
assert.match(oneOffOpenHead, />One-off</, "open one_off task header should show One-off pill");

tileHeadUpdates.length = 0;
sb.handleBotUpdated({
  type: "bot_updated",
  pod_id: "p1",
  bot_id: "t-oneoff-1",
  payload: {
    id: "t-oneoff-1",
    kind: "task",
    task_status: "closed",
    task_mode: "one_off",
    task_title: "Install jq",
    task_result: "Installed jq 1.7",
  },
});
assert.ok(sb.findTileLeafByBotId(sb.state.tileRoot, "t-oneoff-1"), "manually opened one-off tile must stay open when task auto-closes");
assert.equal(sb.findBot("t-oneoff-1").task_status, "closed");
assert.equal(tileHeadUpdates.length, 1);
assert.match(tileHeadUpdates[0].html, />Closed</, "closed one-off tile header should show Closed pill");
assert.doesNotMatch(tileHeadUpdates[0].html, />One-off</, "Closed pill replaces mode pill when closed");

console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("task auto-open VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}

func TestBotDisableAutoTasksToggleVM(t *testing.T) {
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for bot disable_auto_tasks VM test")
	}

	appJS, slice := appJSForVM(t)
	for _, want := range []string{
		`name="auto_tasks"`,
		`id="bot-auto-tasks-check"`,
		`Let this bot start tasks on its own for work it is asked to do`,
		`"disable_auto_tasks"`,
	} {
		if !strings.Contains(appJS, want) {
			t.Errorf("app.js missing %q", want)
		}
	}

	code := strings.Join([]string{
		slice("function collectBot(form)", "// Streams a raw"),
		slice("function collectBotBody(form)", "// Called before the modal's contents"),
		slice("// takeTaskRecord puts what the server sent", "function handleBotDeleted(ev)"),
	}, "\n")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

const bot1 = { id: "b1", pod_id: "p1", name: "coder", display_name: "Coder", kind: "bot", disable_auto_tasks: false };
class FakeFormData {
  constructor(form) { this.form = form; }
  get(k) { return this.form._vals[k] ?? ""; }
}
const promptFetches = [];
const builtinEl = { value: "initial", isConnected: true };
const sb = {
  console,
  setTimeout,
  clearTimeout,
  document: { querySelector: () => null },
  $$: () => [],
  FormData: FakeFormData,
  state: { userMenuOpen: false },
  normalizeAvatarHead: (h) => h || "ratchet",
  parseAvatarConfigObject: () => ({}),
  RATCHET_CONFIG_KEYS: [],
  GOLDENEYE_CONFIG_KEYS: [],
  PHOSPHOR_THEME_KEYS: {},
  buildRatchetConfigFromForm: () => ({}),
  findBot: (id) => (id === "b1" ? bot1 : null),
  findParentBot: () => null,
  findPodForBot: () => ({ id: "p1" }),
  isTaskBot: (b) => Boolean(b && b.kind === "task"),
  renderSidebar: () => {},
  renderHeader: () => {},
  findTileElForBot: () => null,
  refreshTaskTileHeadsOfParent: () => {},
  getVisibleTileLeaves: () => [],
  deselectArchivedOrRemovedBot: () => {},
  deselectChildTaskIfParentArchived: () => {},
  refreshOpenPodBotsPane: () => {},
  toast: () => {},
  esc: (v) => String(v),
  syncBashWritesNote: () => {},
  api: async (url, opts) => {
    if (url.includes("/builtin-system-prompt")) {
      promptFetches.push(url);
      return { builtin_prompt: bot1.disable_auto_tasks ? "core only" : "core + ## Working Through Tasks" };
    }
    if (opts && opts.method === "PUT") {
      // Simulate real Go server: bot_updated SSE lands BEFORE the HTTP 200 resolves!
      sb.handleBotUpdated({ type: "bot_updated", bot_id: "b1", payload: { id: "b1", disable_auto_tasks: opts.body.disable_auto_tasks } });
      return { id: "b1", disable_auto_tasks: opts.body.disable_auto_tasks };
    }
    return {};
  },
};
sb.structuredClone = structuredClone;
vm.createContext(sb);
vm.runInContext(require("node:fs").readFileSync("../../web/settings-form.js", "utf8").replace(/^export /gm, ""), sb);
vm.runInContext(process.env.SEC_CODE, sb);

let cbState = true;
const form = {
  dataset: { podId: "p1", botId: "b1" },
  _vals: { name: "coder", display_name: "Coder", avatar_head: "ratchet", temperature: "0.7", context_window: "262144" },
  addEventListener: () => {},
  querySelectorAll: () => [],
  querySelector: (sel) => {
    if (sel === 'input[name="auto_tasks"]') return { checked: cbState };
    if (sel === "#bot-builtin-system-prompt") return builtinEl;
    return null;
  },
};

assert.equal(sb.collectBot(form).disable_auto_tasks, false, "checked toggle means disable_auto_tasks=false");
cbState = false;
assert.equal(sb.collectBot(form).disable_auto_tasks, true, "unchecked toggle means disable_auto_tasks=true");

sb.handleBotUpdated({ type: "bot_updated", bot_id: "b1", payload: { id: "b1", disable_auto_tasks: true } });
assert.equal(bot1.disable_auto_tasks, true, "handleBotUpdated propagates disable_auto_tasks=true");
sb.handleBotUpdated({ type: "bot_updated", bot_id: "b1", payload: { id: "b1", disable_auto_tasks: false } });
assert.equal(bot1.disable_auto_tasks, false, "handleBotUpdated propagates disable_auto_tasks=false");

// Defect 2: runBotAutosave must still refresh #bot-builtin-system-prompt when
// bot_updated SSE arrives BEFORE PUT resolves.
(async () => {
  cbState = true;
  sb.wireBotAutosave(form);
  const st = vm.runInContext("botAutosave", sb);
  promptFetches.length = 0;
  cbState = false;
  await sb.runBotAutosave(st);
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(promptFetches.length, 1, "must refetch builtin prompt despite SSE-before-HTTP race");
  assert.equal(builtinEl.value, "core only");

  // Re-enabling also refreshes builtin prompt.
  cbState = true;
  await sb.runBotAutosave(st);
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(promptFetches.length, 2, "must refetch builtin prompt when re-enabling");
  assert.equal(builtinEl.value, "core + ## Working Through Tasks");

  console.log("ok");
})().catch((e) => { console.error(e); process.exit(1); });
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bot disable_auto_tasks VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
