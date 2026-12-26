package ui

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Closing a task from its own tile's ⋯ menu also closes that tile through the
// same closeTile path as the tile's × button once the close-task API succeeds.
// Canceling the modal, failing the request, or closing from the sidebar leaves
// the tile open; other tiles (parent bot, sibling tasks) are unaffected.
func TestCloseTaskFromTileClosesTileVM(t *testing.T) {
	appJS, slice := appJSForVM(t)

	if !strings.Contains(appJS, `case "task-close":`+"\n"+`      void taskCloseAction(el.dataset.taskId, { tileId: el.dataset.tileId || "" });`) {
		t.Fatalf("app.js must pass tileId from task-close menu item into taskCloseAction")
	}

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for close-task tile VM test")
	}

	code := strings.Join([]string{
		tilesScriptForVM(t),
		slice("const ESC_MAP =", "function num("),
		slice("const CHAT_TILE_LAYOUT_KEY = ", "const CHAT_TILE_RESIZER_PX"),
		`const WS_TILE_LAYOUT_KEY = "ratchet.wsTileLayout";`,
		`const SIDEBAR_MIGRATED_KEY = "ratchet.sidebarMigrated";`,
		`var sidebarMigrationFlagPending = false;`,
		slice("function persistSelectedBot()", "function filesTreeModeInitial()"),
		slice("// The workspaces this tab knows", "// ---------------------------------------------------------------------------\n// 1c."),
		slice("function getVisibleTileLeaves()", "// Responsive layout mode sync."),
		slice("// 1d. Tile workspaces", "// ---------------------------------------------------------------------------\n// 2. Markdown"),
		slice("function activePodBots(pod)", "function archivedPodBots("),
		slice("function isTaskBot(b)", "function openTasksOf("),
		slice("function taskTitle(t)", "function selectedBot()"),
		slice("function selectedBot()", "function getThread("),
		slice("function isPodLocked(pod)", "// Fully scrub a locked encrypted Pod"),
		slice("const closingTasks =", "async function taskReopenAction("),
		slice("function openTaskMenu(", "// Right-click (or long-press)"),
		slice("function renderStatePill(s, bot)", "function pauseBanner("),
		slice("function renderWorkspaceDesktopHTML()", "// ---- Mounted Chat Tile Registry"),
		slice("function chatTitleTooltip(", "function createTileShellEl("),
		slice("function syncBotHash(botId)", "async function refreshPods()"),
		slice("// Highlights the tile holding keyboard focus", "async function stopBot("),
	}, "\n")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

const store = new Map([["ratchet.sidebarMigrated", "1"]]);
const sess = new Map();
const task1 = { id: "task-1", kind: "task", parent_bot_id: "bot-a", pod_id: "pod-1", task_title: "Fix login", task_status: "open" };
const task2 = { id: "task-2", kind: "task", parent_bot_id: "bot-a", pod_id: "pod-1", task_title: "Sibling task", task_status: "open" };
const botA = { id: "bot-a", pod_id: "pod-1", display_name: "Ada", tasks: [task1, task2] };
const pods = [{ id: "pod-1", slug: "alpha", display_name: "Alpha Pod", bots: [botA] }];
const allBots = [botA, task1, task2];

const mainEl = { innerHTML: "" };
const toasts = [];
let ctxMenuItems = "";
let modalOpen = false;
let modalHTML = "";
let closeApiImpl = async () => ({});
const closeApiCalls = [];
const disposedTiles = [];

const makeForm = (html) => {
  const taskMatch = html.match(/data-task-id="([^"]*)"/);
  const tileMatch = html.match(/data-tile-id="([^"]*)"/);
  const submitBtn = { disabled: false, textContent: "Close Task", setAttribute: () => {}, removeAttribute: () => {}, focus: () => {} };
  const notifyCb = { checked: false };
  return {
    dataset: {
      taskId: taskMatch ? taskMatch[1] : "",
      ...(tileMatch ? { tileId: tileMatch[1] } : {}),
    },
    submitBtn,
    notifyCb,
    querySelector: (sel) => (sel === 'input[name="notify_parent"]' ? notifyCb : null),
  };
};

class MiniFormData {
  constructor() {}
  get() { return ""; }
}

const sb = {
  FormData: MiniFormData,
  setTimeout,
  clearTimeout,
  POD_LOCKED_EMOJI: "L",
  location: { pathname: "/", search: "", hash: "" },
  history: {
    replaceState: (_s, _t, url) => {
      const idx = String(url).indexOf("#");
      sb.location.hash = idx >= 0 ? String(url).slice(idx) : "";
    },
    pushState: () => {},
    go: () => {},
  },
  document: { hidden: false, activeElement: null, querySelector: () => null },
  queueMicrotask: (fn) => fn(),
  state: {
    pods,
    tileRoot: null,
    focusedTileId: "",
    focusedToolTileId: "",
    narrowTileId: "",
    selectedBotId: null,
    selectedLockedPodId: null,
    mountedBotId: null,
    tileMode: "wide",
    tileCollapsed: false,
    paneMenuOpen: false,
    userMenuOpen: false,
    unreadCountByBot: new Map(),
    botToolDots: new Map(),
    terminalsByTile: new Map(),
  },
  voice: { state: "idle", target: null },
  storageGet: (k) => (store.has(k) ? store.get(k) : null),
  storageSet: (k, v) => store.set(k, String(v)),
  storageRemove: (k) => store.delete(k),
  sessionStorageGet: (k) => (sess.has(k) ? sess.get(k) : null),
  sessionStorageSet: (k, v) => sess.set(k, String(v)),
  findBot: (id) => allBots.find((b) => b.id === id) || null,
  findPodForBot: (id) => (allBots.some((b) => b.id === id) ? pods[0] : null),
  findParentBot: (id) => {
    const b = allBots.find((x) => x.id === id);
    return b && b.parent_bot_id ? allBots.find((x) => x.id === b.parent_bot_id) || null : null;
  },
  botStateOf: () => ({ state: "sleeping" }),
  isBotActive: () => false,
  botToolDotHTML: () => "",
  chatStatusDotHTML: () => "",
  contextPieHTML: () => "",
  taskStatusPillHTML: () => "<span>Closed</span>",
  isPodEditorOrOwner: () => true,
  getTerminalTileCtrl: () => null,
  captureComposerDraft: () => {},
  closePaneMenu: () => {},
  finishVoice: () => { sb.voice.state = "idle"; },
  pruneUnfocusedAutoTts: () => {},
  renderSidebar: () => {},
  renderHeader: () => {},
  renderMain: () => {
    const vis = vm.runInContext("getVisibleTileLeaves()", sb);
    mainEl.innerHTML = vis.length ? vis.map((l) => l.botId || l.kind).join(",") : vm.runInContext("emptyState()", sb);
  },
  syncWorkspacePane: () => {},
  ensureVisibleTileThreadsLoaded: async () => {},
  syncTwaPttArm: () => {},
  sendPresence: () => {},
  markBotRead: (id) => sb.state.unreadCountByBot.delete(id),
  ensureSpeechHistoryLoaded: () => {},
  getThread: () => ({ loaded: true }),
  loadThread: async () => {},
  disposeMountedTileEl: (id) => disposedTiles.push(id),
  getTileElById: () => ({ isConnected: true, querySelector: () => null }),
  $$: () => [],
  toast: (msg, kind) => toasts.push({ msg, kind }),
  field: (_label, body) => body,
  findFormSubmitButton: (form) => (form ? form.submitBtn : null),
  openModal: (_title, bodyHTML) => { modalOpen = true; modalHTML = bodyHTML; },
  closeModal: () => { modalOpen = false; modalHTML = ""; },
  closeTaskById: async (taskId, payload) => {
    closeApiCalls.push({ taskId, payload });
    return closeApiImpl(taskId, payload);
  },
  contextMenuItemHTML: (_label, action, o) => "[" + action + " " + ((o && o.extra) || "") + "]",
  openContextMenu: (_trigger, items) => { ctxMenuItems = items; },
  api: () => Promise.resolve({}),
  scheduleAdoptStoredTileLayout: () => {},
};

vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
const run = (src) => vm.runInContext(src, sb);
const shape = (n) => !n ? "-" : n.type === "split" ? n.dir[0] + "(" + shape(n.a) + "," + shape(n.b) + ")" : n.kind ? n.kind + "@" + n.podId : "chat:" + n.botId;

(async () => {
  // 1. Tile title bar renders data-tile-id on the task menu button; openTaskMenu forwards it onto task-close.
  run('selectBot("bot-a")');
  run('selectBot("task-1")');
  const task1Leaf = run('findTileLeafByBotId(state.tileRoot, "task-1")');
  assert.ok(task1Leaf, "task-1 leaf exists");
  const headHTML = run("renderTileHeadHTML")(task1Leaf, task1, pods[0]);
  assert.ok(
    headHTML.includes('data-action="task-menu" data-task-id="task-1" data-tile-id="' + task1Leaf.id + '"'),
    "tile head ⋯ button carries data-tile-id: " + headHTML
  );

  // Trigger from tile (via dataset.tileId) carries data-tile-id onto task-close.
  run("openTaskMenu")({ dataset: { taskId: "task-1", tileId: task1Leaf.id } });
  assert.ok(ctxMenuItems.includes('[task-close data-task-id="task-1" data-tile-id="' + task1Leaf.id + '"]'));

  // Trigger from tile (via ancestor .chat-tile when dataset.tileId absent) also carries data-tile-id.
  run("openTaskMenu")({
    dataset: { taskId: "task-1" },
    closest: (sel) => (sel === ".chat-tile" ? { dataset: { tileId: task1Leaf.id } } : null),
  });
  assert.ok(ctxMenuItems.includes('[task-close data-task-id="task-1" data-tile-id="' + task1Leaf.id + '"]'));

  // Trigger from sidebar does NOT carry data-tile-id onto task-close.
  run("openTaskMenu")({ dataset: { taskId: "task-1" }, closest: () => null });
  assert.ok(ctxMenuItems.includes('[task-close data-task-id="task-1"]'));
  assert.ok(!ctxMenuItems.includes("data-tile-id"));

  // 2. Canceling the confirm modal leaves the tile open and fires no API call.
  run("taskCloseAction")("task-1", { tileId: task1Leaf.id });
  assert.equal(modalOpen, true);
  assert.ok(modalHTML.includes('data-tile-id="' + task1Leaf.id + '"'));
  sb.closeModal();
  assert.equal(closeApiCalls.length, 0);
  assert.equal(shape(sb.state.tileRoot), "h(chat:bot-a,chat:task-1)");

  // 3. Request failure keeps the tile open, keeps the modal open, re-enables submit, and shows error toast.
  run("taskCloseAction")("task-1", { tileId: task1Leaf.id });
  let form = makeForm(modalHTML);
  closeApiImpl = async () => { throw new Error("server boom"); };
  await run("saveCloseTask")(form);
  assert.equal(modalOpen, true, "modal stays open on failure");
  assert.equal(form.submitBtn.disabled, false, "submit button re-enabled on failure");
  assert.equal(toasts.at(-1).kind, "error");
  assert.equal(shape(sb.state.tileRoot), "h(chat:bot-a,chat:task-1)", "tile stays open on failure");
  assert.equal(sb.state.selectedBotId, "task-1");

  // 4. Open a sibling task tile too; closing task-1 from its tile (even while unfocused!) closes ONLY task-1's tile.
  run('selectBot("task-2")');
  assert.equal(sb.state.selectedBotId, "task-2", "task-2 holds focus");
  const task1LeafNow = run('findTileLeafByBotId(state.tileRoot, "task-1")');
  const task2LeafNow = run('findTileLeafByBotId(state.tileRoot, "task-2")');
  assert.ok(task1LeafNow && task2LeafNow);
  run("taskCloseAction")("task-1", { tileId: task1LeafNow.id });
  form = makeForm(modalHTML);
  closeApiImpl = async () => ({ id: "task-1", task_status: "closed" });
  await run("saveCloseTask")(form);
  assert.equal(modalOpen, false, "modal closes on success");
  assert.equal(toasts.at(-1).kind, "ok");
  assert.equal(run('findTileLeafByBotId(state.tileRoot, "task-1")'), null, "task-1 tile closed");
  assert.ok(run('findTileLeafByBotId(state.tileRoot, "bot-a")'), "parent tile remains open");
  assert.ok(run('findTileLeafByBotId(state.tileRoot, "task-2")'), "sibling task tile remains open");
  assert.equal(sb.state.selectedBotId, "task-2", "focus stays on task-2 when closing unfocused task-1 tile");
  assert.ok(disposedTiles.includes(task1LeafNow.id), "closeTile disposed mounted tile element");

  // 5. Closing from the sidebar (no tileId) leaves an open tile for that task intact.
  run("taskCloseAction")("task-2");
  assert.ok(!modalHTML.includes("data-tile-id"), "sidebar close modal has no data-tile-id");
  form = makeForm(modalHTML);
  await run("saveCloseTask")(form);
  assert.equal(modalOpen, false);
  assert.ok(run('findTileLeafByBotId(state.tileRoot, "task-2")'), "sidebar close leaves task-2 tile open");

  // 6. Stale tile guard: if the tile leaf now shows a different bot, do NOT close it.
  const botALeaf = run('findTileLeafByBotId(state.tileRoot, "bot-a")');
  run("taskCloseAction")("task-2", { tileId: botALeaf.id });
  form = makeForm(modalHTML);
  await run("saveCloseTask")(form);
  assert.ok(run('findTileLeafByBotId(state.tileRoot, "bot-a")'), "tile belonging to another bot must not be closed");

  // 7. Closing a focused task tile when another tile remains focuses the surviving neighbor.
  run('focusTile("' + task2LeafNow.id + '")');
  run("taskCloseAction")("task-2", { tileId: task2LeafNow.id });
  form = makeForm(modalHTML);
  await run("saveCloseTask")(form);
  assert.equal(shape(sb.state.tileRoot), "chat:bot-a");
  assert.equal(sb.state.selectedBotId, "bot-a", "focus moves to surviving tile bot-a");
  assert.equal(sb.location.hash, "#/bot/bot-a");

  // 8. Closing the sole remaining task tile from its tile transitions to empty-workspace desktop & clears hash.
  run('selectBot("task-2")');
  run("closeTile")(run('findTileLeafByBotId(state.tileRoot, "bot-a")').id);
  assert.equal(shape(sb.state.tileRoot), "chat:task-2");
  assert.equal(sb.location.hash, "#/bot/task-2");
  const soleLeaf = run('findTileLeafByBotId(state.tileRoot, "task-2")');
  run("taskCloseAction")("task-2", { tileId: soleLeaf.id });
  form = makeForm(modalHTML);
  await run("saveCloseTask")(form);
  assert.equal(sb.state.tileRoot, null, "sole task tile closed to empty workspace");
  assert.equal(sb.state.focusedTileId, "");
  assert.equal(sb.state.selectedBotId, null);
  assert.equal(sb.location.hash, "", "bot hash cleared when last tile closes");
  assert.match(mainEl.innerHTML, /workspace-desktop-title">Workspace 1</);
  const persisted = JSON.parse(store.get("ratchet.tileWorkspaces.v1"));
  assert.equal(persisted.workspaces[0].tileRoot, null, "persisted workspace layout records empty tileRoot");
  assert.equal(persisted.workspaces[0].focusedTileId, "", "persisted workspace layout clears focusedTileId");

  console.log("ok");
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("close-task tile VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}

// Regression test for narrow-viewport (isNarrowWorkspace() === true) sole-tile
// close: openModal pushes a mobile-back history layer; saveCloseTask calls
// closeModal() (queuing flushPendingUnwind) then closeTile() (clearing the
// hash). When history.go(-1) fires popstate -> hashchange, the unwind must
// clear the popped entry's stale #/bot/<task> hash so hashchange does not
// immediately re-open the closed task tile, and a subsequent Browser Back must
// not resurrect the tile or open a stale modal.
func TestCloseSoleTaskTileNarrowUnwindVM(t *testing.T) {
	_, slice := appJSForVM(t)

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for narrow close-task unwind VM test")
	}

	popListener := slice(`window.addEventListener("popstate", () => {`, "\n\n  if (!sidebar) return;")
	hashListener := slice(`window.addEventListener("hashchange", () => {`, "\n  setInterval(() => {")

	code := strings.Join([]string{
		tilesScriptForVM(t),
		slice("const ESC_MAP =", "function num("),
		slice("const CHAT_TILE_LAYOUT_KEY = ", "const CHAT_TILE_RESIZER_PX"),
		`const WS_TILE_LAYOUT_KEY = "ratchet.wsTileLayout";`,
		`const SIDEBAR_MIGRATED_KEY = "ratchet.sidebarMigrated";`,
		`var sidebarMigrationFlagPending = false;`,
		slice("function persistSelectedBot()", "function filesTreeModeInitial()"),
		slice("// The workspaces this tab knows", "// ---------------------------------------------------------------------------\n// 1c."),
		slice("function getVisibleTileLeaves()", "// Responsive layout mode sync."),
		slice("// 1d. Tile workspaces", "// ---------------------------------------------------------------------------\n// 2. Markdown"),
		slice("function activePodBots(pod)", "function archivedPodBots("),
		slice("function isTaskBot(b)", "function openTasksOf("),
		slice("function taskTitle(t)", "function selectedBot()"),
		slice("function selectedBot()", "function getThread("),
		slice("function isPodLocked(pod)", "// Fully scrub a locked encrypted Pod"),
		slice("const mobileBackStack = [];", "function sidebarCollapsed()"),
		slice("const closingTasks =", "async function taskReopenAction("),
		slice("function renderWorkspaceDesktopHTML()", "// ---- Mounted Chat Tile Registry"),
		slice("function openModal(title, bodyHTML, opts = {})", "function openImageLightbox("),
		slice("function syncBotHash(botId)", "async function refreshPods()"),
		slice("function deepLinkBotIdFromHash()", "// ---- Focused-tab presence heartbeat"),
		slice("// Highlights the tile holding keyboard focus", "async function stopBot("),
		popListener,
		hashListener,
	}, "\n")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

const store = new Map([["ratchet.sidebarMigrated", "1"]]);
const sess = new Map();
const task1 = { id: "task-1", kind: "task", parent_bot_id: "bot-a", pod_id: "pod-1", task_title: "Fix login", task_status: "open" };
const botA = { id: "bot-a", pod_id: "pod-1", display_name: "Ada", tasks: [task1] };
const pods = [{ id: "pod-1", slug: "alpha", display_name: "Alpha Pod", bots: [botA] }];
const allBots = [botA, task1];

const mainEl = { innerHTML: "" };
const listeners = { popstate: [], hashchange: [] };

// Faithful browser-like history + location model:
// - URL resolution uses WHATWG new URL(url, cur) so replaceState(null, "", "")
//   does NOT strip a hash, while replaceState(null, "", pathname + search) DOES.
// - history.go(delta) asynchronously moves the index, updates location, fires
//   popstate, and if the traversed entry's fragment differed from the previous
//   entry's fragment, fires hashchange right after popstate (matching Firefox).
const entries = [{ url: "http://example.test/", state: null }];
let idx = 0;
let pendingNavs = [];

const currentURL = () => new URL(entries[idx].url);
const locationObj = {
  get href() { return entries[idx].url; },
  get pathname() { return currentURL().pathname; },
  get search() { return currentURL().search; },
  get hash() { return currentURL().hash; },
};

const flushNavs = async () => {
  // Drain microtasks (queueMicrotask(flushPendingUnwind)) and queued navigations.
  for (let round = 0; round < 20; round++) {
    await new Promise((r) => setImmediate(r));
    if (!pendingNavs.length) continue;
    const nav = pendingNavs.shift();
    const nextIdx = idx + nav.delta;
    if (nextIdx < 0 || nextIdx >= entries.length) continue;
    const oldHash = locationObj.hash;
    idx = nextIdx;
    const newHash = locationObj.hash;
    for (const fn of listeners.popstate) fn({ state: entries[idx].state });
    if (oldHash !== newHash) {
      for (const fn of listeners.hashchange) fn({ oldURL: nav.oldURL, newURL: entries[idx].url });
    }
  }
};

const historyObj = {
  get length() { return entries.length; },
  pushState(st, _title, url) {
    const resolved = url === undefined ? entries[idx].url : new URL(String(url), entries[idx].url).href;
    entries.splice(idx + 1);
    entries.push({ url: resolved, state: st });
    idx = entries.length - 1;
  },
  replaceState(st, _title, url) {
    const resolved = url === undefined ? entries[idx].url : new URL(String(url), entries[idx].url).href;
    entries[idx] = { url: resolved, state: st };
  },
  go(delta) {
    pendingNavs.push({ delta, oldURL: entries[idx].url });
  },
  back() {
    this.go(-1);
  },
};

const modalRoot = {
  _html: "",
  get innerHTML() { return this._html; },
  set innerHTML(v) { this._html = String(v || ""); },
  get childElementCount() { return this._html.trim() ? 1 : 0; },
  querySelector(sel) {
    if (sel === ".modal-backdrop") return { addEventListener() {} };
    if (sel === ".modal") return {};
    return null;
  },
};

const makeForm = (html) => {
  const taskMatch = html.match(/data-task-id="([^"]*)"/);
  const tileMatch = html.match(/data-tile-id="([^"]*)"/);
  const submitBtn = { disabled: false, textContent: "Close Task", setAttribute: () => {}, removeAttribute: () => {}, focus: () => {} };
  const notifyCb = { checked: false };
  return {
    dataset: {
      taskId: taskMatch ? taskMatch[1] : "",
      ...(tileMatch ? { tileId: tileMatch[1] } : {}),
    },
    submitBtn,
    notifyCb,
    querySelector: (sel) => (sel === 'input[name="notify_parent"]' ? notifyCb : null),
  };
};

class MiniFormData {
  constructor() {}
  get() { return ""; }
}

const sb = {
  FormData: MiniFormData,
  setTimeout,
  clearTimeout,
  window: {
    innerWidth: 390,
    addEventListener: (type, fn) => { if (listeners[type]) listeners[type].push(fn); },
  },
  location: locationObj,
  history: historyObj,
  document: { hidden: false, activeElement: null, querySelector: () => null },
  queueMicrotask: (fn) => queueMicrotask(fn),
  $: (sel) => (sel === "#modal-root" ? modalRoot : null),
  $$: () => [],
  state: {
    pods,
    tileRoot: null,
    focusedTileId: "",
    focusedToolTileId: "",
    narrowTileId: "",
    selectedBotId: null,
    selectedLockedPodId: null,
    mountedBotId: null,
    tileMode: "wide",
    tileCollapsed: true,
    paneMenuOpen: false,
    userMenuOpen: false,
    unreadCountByBot: new Map(),
    botToolDots: new Map(),
    terminalsByTile: new Map(),
  },
  voice: { state: "idle", target: null },
  storageGet: (k) => (store.has(k) ? store.get(k) : null),
  storageSet: (k, v) => store.set(k, String(v)),
  storageRemove: (k) => store.delete(k),
  sessionStorageGet: (k) => (sess.has(k) ? sess.get(k) : null),
  sessionStorageSet: (k, v) => sess.set(k, String(v)),
  isNarrowWorkspace: () => true,
  isModalOpen: () => modalRoot.childElementCount > 0,
  formatModalFooterAttrs: () => "",
  flushBotAutosaveOnTeardown: () => {},
  stopPodTopPolling: () => {},
  stopPairCountdown: () => {},
  stopSSHPairCountdown: () => {},
  syncAvatarTVMeta: () => {},
  closeUserMenu: () => {},
  closePaneMenu: () => {},
  closeComposerMenus: () => {},
  sidebarCollapsed: () => true,
  setSidebarCollapsed: () => {},
  showNarrowChat: () => {},
  scrollToLatest: () => {},
  findTileElForBot: () => null,
  syncOnResume: () => {},
  findBot: (id) => allBots.find((b) => b.id === id) || null,
  initialDeepLinkHandled: true,
  findPodForBot: (id) => (allBots.some((b) => b.id === id) ? pods[0] : null),
  findParentBot: (id) => {
    const b = allBots.find((x) => x.id === id);
    return b && b.parent_bot_id ? allBots.find((x) => x.id === b.parent_bot_id) || null : null;
  },
  isPodEditorOrOwner: () => true,
  getTerminalTileCtrl: () => null,
  captureComposerDraft: () => {},
  finishVoice: () => { sb.voice.state = "idle"; },
  pruneUnfocusedAutoTts: () => {},
  renderSidebar: () => {},
  renderHeader: () => {},
  renderMain: () => {
    const vis = vm.runInContext("getVisibleTileLeaves()", sb);
    mainEl.innerHTML = vis.length ? vis.map((l) => l.botId || l.kind).join(",") : vm.runInContext("emptyState()", sb);
  },
  syncWorkspacePane: () => {},
  ensureVisibleTileThreadsLoaded: async () => {},
  syncTwaPttArm: () => {},
  sendPresence: () => {},
  markBotRead: (id) => sb.state.unreadCountByBot.delete(id),
  ensureSpeechHistoryLoaded: () => {},
  getThread: () => ({ loaded: true }),
  loadThread: async () => {},
  disposeMountedTileEl: () => {},
  getTileElById: () => ({ isConnected: true, querySelector: () => null }),
  toast: () => {},
  field: (_label, body) => body,
  findFormSubmitButton: (form) => (form ? form.submitBtn : null),
  closeTaskById: async () => ({ id: "task-1", task_status: "closed" }),
  api: () => Promise.resolve({}),
  scheduleAdoptStoredTileLayout: () => {},
};

vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
const run = (src) => vm.runInContext(src, sb);

(async () => {
  // 1. Sole chat tile on narrow viewport: modal open -> submit -> unwind -> popstate -> hashchange.
  // Start with a prior clean entry "/" so we can also test Browser Back afterwards.
  historyObj.pushState(null, "", "http://example.test/?demo=1");
  run('selectBot("task-1")');
  const soleLeaf = run('findTileLeafByBotId(state.tileRoot, "task-1")');
  assert.ok(soleLeaf);
  assert.equal(locationObj.hash, "#/bot/task-1");
  assert.equal(locationObj.search, "?demo=1");

  run("taskCloseAction")("task-1", { tileId: soleLeaf.id });
  assert.equal(sb.isModalOpen(), true, "close-task modal opened");
  assert.deepEqual([...run("mobileBackStack")], ["modal"], "modal pushed onto mobileBackStack");
  const form = makeForm(modalRoot.innerHTML);
  await run("saveCloseTask")(form);
  await flushNavs();

  assert.equal(sb.isModalOpen(), false, "modal closed");
  assert.equal(sb.state.tileRoot, null, "sole task tile must stay closed after unwind/popstate/hashchange");
  assert.equal(sb.state.selectedBotId, null, "selectedBotId must remain null");
  assert.equal(locationObj.hash, "", "location.hash must stay cleared on popped entry");
  assert.equal(locationObj.search, "?demo=1", "query string must be preserved when clearing hash");
  assert.match(mainEl.innerHTML, /workspace-desktop-title">Workspace 1</);
  const persisted = JSON.parse(store.get("ratchet.tileWorkspaces.v1"));
  assert.equal(persisted.workspaces[0].tileRoot, null, "persisted workspace layout stays empty");

  // Browser Back after closing must not resurrect the tile or open a stale modal.
  historyObj.back();
  await flushNavs();
  assert.equal(sb.state.tileRoot, null, "Back after closing must not resurrect task tile");
  assert.equal(sb.isModalOpen(), false, "Back after closing must not open a stale modal");
  assert.equal(locationObj.hash, "", "Back entry has no stale bot hash");

  // 2. Multi-tile on narrow viewport: closing focused task-1 switches to bot-a and keeps #/bot/bot-a.
  run('selectBot("bot-a")');
  run('selectBot("task-1")');
  const t1Leaf = run('findTileLeafByBotId(state.tileRoot, "task-1")');
  assert.equal(locationObj.hash, "#/bot/task-1");
  run("taskCloseAction")("task-1", { tileId: t1Leaf.id });
  await run("saveCloseTask")(makeForm(modalRoot.innerHTML));
  await flushNavs();
  assert.equal(run('findTileLeafByBotId(state.tileRoot, "task-1")'), null, "task-1 tile closed");
  assert.ok(run('findTileLeafByBotId(state.tileRoot, "bot-a")'), "bot-a tile remains open");
  assert.equal(sb.state.selectedBotId, "bot-a");
  assert.equal(locationObj.hash, "#/bot/bot-a", "unwind restores bot-a hash");

  // 3. Mobile back gesture while Close Task modal is open closes modal and keeps tile open.
  run('selectBot("task-1")');
  const t1Again = run('findTileLeafByBotId(state.tileRoot, "task-1")');
  run("taskCloseAction")("task-1", { tileId: t1Again.id });
  assert.equal(sb.isModalOpen(), true);
  historyObj.back();
  await flushNavs();
  assert.equal(sb.isModalOpen(), false, "Back gesture closes modal");
  assert.ok(run('findTileLeafByBotId(state.tileRoot, "task-1")'), "Back gesture leaves task tile open");
  assert.equal(locationObj.hash, "#/bot/task-1");

  console.log("ok");
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("narrow close-task unwind VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}

// TestCloseTaskButtonUnitTests runs web/close-task.test.mjs: the button while the server closes the task.
func TestCloseTaskButtonUnitTests(t *testing.T) {
	nodePath := findNodeBinary()
	if nodePath == "" {
		t.Skip("node not installed")
	}
	if out, err := exec.Command(nodePath, "--test", "../../web/close-task.test.mjs").CombinedOutput(); err != nil {
		t.Fatalf("node --test web/close-task.test.mjs failed: %v\n%s", err, out)
	}
}
