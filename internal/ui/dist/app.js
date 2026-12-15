import { avatarTV, getStaticAvatarDataURL, resolveBotChannel, normalizeAvatarHead, AVATAR_HEADS, GOLDENEYE_PRESETS, GOLDENEYE_SHAPES, RATCHET_THEMES, PHOSPHOR_THEME_KEYS, phosphorThemesFor, phosphorThemeId, RATCHET_HEAD_SHAPES, RATCHET_TORSO_SHAPES, RATCHET_CHEST_STYLES, RATCHET_CHEST_ICONS, pickRandomRatchetTheme, normalizeRatchetConfig, resolveRatchetPalette, compileSvgToBeams } from "/avatar.js";
import { paintGoldeneyeTemplate, paintGoldeneyeTorsoTemplate, GOLDENEYE_TORSO_PRESETS, GOLDENEYE_TORSO_STYLES } from "/goldeneye.js";

// Ratchet Web UI — a zero-dependency, reactive single-page application.
//
// It talks to the control-plane REST/SSE API described in internal/model/api.go
// and renders the pod-grouped, dark-mode studio from docs/design.md section 8.
// No framework, no CDN, no build step beyond web/build.mjs copying these files
// (plus the vendored marked/mermaid UMD bundles) into internal/ui/dist/.
//
// Module sections:
//   1. Utilities & state
//   2. Markdown (marked) + Mermaid + inline SVG + workspace images
//   3. Header / sidebar
//   4. Timeline (turn-grouped activity strips, interview cards)
//   5. Thread mount & non-destructive region updates
//   6. Composer (paste/drop upload, draw, interview kickoff)
//   7. Drawing & annotation studio
//   8. Interview interface
//   9. Modals (pods, bots, skills, schedules, logs)
//  10. SSE live stream
//  11. Event delegation & boot

"use strict";

// ---------------------------------------------------------------------------
// 1. Utilities & state
// ---------------------------------------------------------------------------

const $ = (sel, root = document) => root.querySelector(sel);
const $$ = (sel, root = document) => [...root.querySelectorAll(sel)];

const ESC_MAP = {
  "&": "&amp;",
  "<": "&lt;",
  ">": "&gt;",
  '"': "&quot;",
  "'": "&#39;",
};
function esc(s) {
  return String(s ?? "").replace(/[&<>"']/g, (c) => ESC_MAP[c]);
}
function escAttr(s) {
  return esc(s);
}
function num(v, d) {
  return v === undefined || v === null || v === "" ? d : v;
}
function b64encode(str) {
  return btoa(unescape(encodeURIComponent(String(str ?? ""))));
}
function b64decode(str) {
  return decodeURIComponent(escape(atob(String(str ?? ""))));
}

const LOGO_SVG = `
<svg class="logo-mark" viewBox="0 0 24 24" fill="none" aria-hidden="true">
  <circle cx="12" cy="12" r="4.4" stroke="#4f9cf9" stroke-width="2"/>
  <path d="M12 2.5v2.5M12 19v2.5M2.5 12H5M19 12h2.5M5.3 5.3l1.8 1.8M16.9 16.9l1.8 1.8M18.7 5.3l-1.8 1.8M7.1 16.9l-1.8 1.8" stroke="#4f9cf9" stroke-width="2" stroke-linecap="round"/>
</svg>`;

const DRAW_COLORS = ["#f8fafc", "#4f9cf9", "#39c5cf", "#7ee787", "#e3b341", "#f85149", "#b488f9"];
const DRAW_WIDTHS = [
  { v: 2, label: "S" },
  { v: 4, label: "M" },
  { v: 7, label: "L" },
  { v: 12, label: "XL" },
];
const DRAW_BGS = [
  { id: "dark", label: "Dark Grid" },
  { id: "slate", label: "Slate" },
  { id: "white", label: "White" },
];
const DRAW_TOOLS = [
  { id: "pen", icon: "✏️", label: "Pen" },
  { id: "highlighter", icon: "🖊", label: "Highlighter" },
  { id: "arrow", icon: "↗", label: "Arrow" },
  { id: "line", icon: "╱", label: "Line" },
  { id: "rect", icon: "▭", label: "Rectangle" },
  { id: "ellipse", icon: "◯", label: "Ellipse" },
  { id: "text", icon: "T", label: "Text" },
  { id: "eraser", icon: "⌫", label: "Eraser" },
];

const MERMAID_ERROR_SENTINEL = "__mermaid_error__";
let mermaidSeq = 0;

// Minimum horizontal space inside .shell (after accounting for the left Pods
// sidebar when expanded) required to keep Chat and the /workspace quickbar
// side-by-side without squashing the chat log (~850px chat + ~250px quickbar).
const MIN_SIDE_BY_SIDE_SHELL_PX = 1100;
// At or above this shell width (sidebar accounted for) the File Viewer opens
// side-by-side with the tree rail; below it the viewer shows alone with a tree
// toggle, so Chat is never squashed.
const WIDE_WORKSPACE_SHELL_PX = 1460;
// Simultaneous Files + Terminal split thresholds:
// - Horizontal split (stacked: Files on top, Terminal on bottom) fits whenever
//   Chat + Workspace sit side-by-side (>= 1100px shell) AND the viewport is
//   tall enough (>= 560px) for both panes to show comfortable rows.
// - Vertical split (side-by-side: Chat + Files + Terminal across 3 columns)
//   requires wider horizontal room (>= 1360px shell) and >= 340px height.
const MIN_SPLIT_HORIZONTAL_SHELL_PX = 1100;
const MIN_SPLIT_HORIZONTAL_HEIGHT_PX = 560;
const MIN_SPLIT_VERTICAL_SHELL_PX = 1360;
const MIN_SPLIT_VERTICAL_HEIGHT_PX = 340;
const WS_SPLIT_RESIZER_PX = 6;
const WS_SPLIT_MIN_PANE_HEIGHT_PX = 140;
const WS_SPLIT_MIN_FILES_WIDTH_PX = 240;
const WS_SPLIT_MIN_TERM_WIDTH_PX = 280;
const WS_FILES_SIDE_BY_SIDE_MIN_PX = 540;
// File tree rail sizing when side-by-side with the preview column: initial
// width is treated as the minimum, and widening the tree always preserves at
// least a reachable sliver of the preview pane on the right.
const WS_TREE_MIN_PX = 232;
const WS_PREVIEW_MIN_SLIVER_PX = 120;
const WS_TREE_RESIZER_PX = 6;
let lastWorkspaceBreakpoint = null;
let lastWorkspaceLayoutKey = null;

function workspaceShellWidth() {
  const w = window.innerWidth || document.documentElement.clientWidth || 0;
  const sidebarW = sidebarCollapsed() ? 0 : (w <= 860 ? 230 : 288);
  return Math.max(0, w - sidebarW);
}

function workspaceViewportHeight() {
  return window.innerHeight || document.documentElement.clientHeight || 0;
}

function isNarrowWorkspace() {
  const w = window.innerWidth || document.documentElement.clientWidth || 0;
  if (w <= 640) return true;
  return workspaceShellWidth() < MIN_SIDE_BY_SIDE_SHELL_PX;
}

function canSplitWorkspaceHorizontal() {
  if (isNarrowWorkspace()) return false;
  return (
    workspaceShellWidth() >= MIN_SPLIT_HORIZONTAL_SHELL_PX &&
    workspaceViewportHeight() >= MIN_SPLIT_HORIZONTAL_HEIGHT_PX
  );
}

function canSplitWorkspaceVertical() {
  if (isNarrowWorkspace()) return false;
  return (
    workspaceShellWidth() >= MIN_SPLIT_VERTICAL_SHELL_PX &&
    workspaceViewportHeight() >= MIN_SPLIT_VERTICAL_HEIGHT_PX
  );
}

function canSplitWorkspace() {
  return canSplitWorkspaceHorizontal() || canSplitWorkspaceVertical();
}

function canFlipSplitOrientation() {
  return canSplitWorkspaceHorizontal() && canSplitWorkspaceVertical();
}

function effectiveSplitOrientation() {
  if (state.workspaceSplitOrientation === "vertical") {
    return canSplitWorkspaceVertical() ? "vertical" : "horizontal";
  }
  return canSplitWorkspaceHorizontal() ? "horizontal" : "vertical";
}

// Breakpoint buckets used to lay out the tree rail + file viewer columns.
function workspaceBreakpoint() {
  const w = window.innerWidth || document.documentElement.clientWidth || 0;
  if (w <= 640) return "phone";
  if (isNarrowWorkspace()) return "narrow";
  if (workspaceShellWidth() >= WIDE_WORKSPACE_SHELL_PX) return "wide";
  return "medium";
}

function workspaceResponsiveLayoutKey() {
  return [
    workspaceBreakpoint(),
    canSplitWorkspace() ? 1 : 0,
    canSplitWorkspaceHorizontal() ? 1 : 0,
    canSplitWorkspaceVertical() ? 1 : 0,
  ].join("|");
}

function syncResponsiveWorkspaceMode() {
  const breakpoint = workspaceBreakpoint();
  const layoutKey = workspaceResponsiveLayoutKey();
  if (lastWorkspaceLayoutKey === layoutKey) {
    applyWorkspaceSplit();
    requestAnimationFrame(fitActiveTerminal);
    return;
  }
  const prevBreakpoint = lastWorkspaceBreakpoint;
  const wasSideBySide = prevBreakpoint === "wide" || prevBreakpoint === "medium";
  lastWorkspaceBreakpoint = breakpoint;
  lastWorkspaceLayoutKey = layoutKey;
  // When crossing from side-by-side down into single-pane mode, hide the
  // file browser so the chat log stays visible and unsquashed.
  if ((breakpoint === "narrow" || breakpoint === "phone") && wasSideBySide) {
    setMobileActivePane("chat", { skipLayout: true, skipHistory: true });
  }
  if ((prevBreakpoint === "phone") !== (breakpoint === "phone")) {
    renderHeader();
  }
  applyWorkspaceLayout();
  syncWorkspacePane();
  if (selectedBot()) updateThreadHead(selectedBot());
  requestAnimationFrame(fitActiveTerminal);
}

const state = {
  me: null,
  authMode: "proxy", // "proxy" | "fido" | "dev" — from /api/me.auth_mode
  pods: [], // []model.PodWithDetails
  selectedBotId: null,
  selectedLockedPodId: null, // locked Pod whose lock screen is shown in #main (while pod.bots === [])
  mountedBotId: null, // which bot's full thread DOM is currently mounted
  threads: new Map(), // botId -> {messages, checkpoints, pausedEvents, beforeSeq, hasMore, loaded, loading}
  botStates: new Map(), // botId -> {state, current_activity, seq}
  botLastActivity: new Map(), // botId -> last SSE activity timestamp (ms)
  sse: "connecting", // connecting | open | closed
  sseClientId: "", // client_id assigned by the server on the SSE "connected" event (presence heartbeat)
  syncingOnResume: false, // true while proactively refreshing state after wake / notification deep link
  streams: new Map(), // botId -> {botId, content, reasoning, seq, hydrated, pendingDeltas} live assistant replies
  closedPods: new Set(),
  logs: [],
  unreadErrors: 0,
  readErrorLogKeys: new Set(), // persisted "time|id|source|msg" keys of acknowledged error logs
  userMenuOpen: false,
  composerDrafts: new Map(), // botId -> draft text (persisted across re-renders)
  pendingAttachments: new Map(), // botId -> Array<UploadMediaResponse>
  openGroups: new Set(), // steps drawer keys kept expanded
  tallGroups: new Set(), // legacy per-turn set (superseded by global tallDrawers)
  tallDrawers: false, // global full-height toggle for all Thought & Steps drawers
  openThoughts: new Set(), // thinking drawer keys kept expanded
  interviewDrafts: new Map(), // interviewId -> draft state
  secretDrafts: new Map(), // secretId -> { value, reveal, multiline, submitting } (RAM-only, never persisted)
  dismissingAlerts: new Set(), // alertId currently being dismissed
  openToolFailures: new Set(), // "tf:<botId>:<key>" expanded inline failed-tool cards (RAM-only)
  warnedAutoLockLeases: new Set(), // "<podId>@<unlockedUntil>" leases already toasted on <20% remaining time
  mermaidCache: new Map(), // source -> renderedSVG (or sentinel on failure)
  mermaidInflight: new Map(), // source -> in-flight render Promise
  svgCache: new Map(), // source -> sanitized SVG string (or null)
  stepUpToken: "", // ephemeral 5-minute Vault step-up token for backup key edits
  stepUpExpiresAt: 0,
  oneTimeRecoveryKey: "", // shown once in Security modal after Vault init / key rotation
  workspaceView: "files", // "hidden" | "files" | "terminal" | "split" | "preview" (wide/medium screens)
  workspacePrimaryPane: "files", // "files" | "terminal" fallback when "split" is constrained to 1 pane
  workspaceSplitOrientation: "horizontal", // "horizontal" (stacked) | "vertical" (side-by-side)
  workspaceSplitRatio: null, // custom Files fraction (0.15..0.85) inside #ws-split-body (null = 0.5)
  mobileActivePane: "chat", // "chat" | "files" | "terminal" | "preview" on narrow windows/phones
  podPreviewEnabled: false, // from /api/me.preview_enabled: the server has a preview domain
  unreadShownFile: false, // badge dot on the narrow Files tab when show_file fires off-screen
  workspaceSplitPx: null, // custom pixel width of #workspace-pane (null = CSS defaults)
  workspaceTreePx: null, // custom pixel width of .ws-tree-rail (>= WS_TREE_MIN_PX; null = default)
  workspaceByPod: new Map(), // podId -> workspace pane state
  terminalsByPod: new Map(), // podId -> live terminal controller (xterm + WS)
  lastReadSeqByBot: new Map(), // botId -> seq last read/acknowledged by this browser
  unreadCountByBot: new Map(), // botId -> unread count (persisted, only >0 entries kept)
  countedUnreadSeqs: new Set(), // "botId:seq" already counted toward unread (SSE dedupe)
  ttsVoices: null, // string[] voice catalog fetched from /api/tts/voices
  ttsStyles: null, // voice style presets ({id,label,description,prompt,editable,renderer}) from /api/tts/voices
  previewAvatarHead: "", // transient head shown while the Bot Settings avatar picker is open
  previewAvatarConfig: "", // transient goldeneye config shown while editing Bot Settings
  speechHistory: new Map(), // botId -> { events, hasMore, loaded, loading, loadingOlder }
  speechHistoryModalBotId: "", // bot whose Spoken History modal is currently open
  lastInterruptedCaptionByBot: new Map(), // botId -> last words actually spoken before an interruption
};

// ---- Persisted UI state (localStorage, best-effort) -------------------------
// Storage access is always wrapped so private-browsing storage errors never
// break the app.

function storageGet(key) {
  try {
    return localStorage.getItem(key);
  } catch {
    return null;
  }
}
function storageSet(key, value) {
  try {
    localStorage.setItem(key, value);
  } catch {
    /* storage unavailable (private browsing) */
  }
}
function storageRemove(key) {
  try {
    localStorage.removeItem(key);
  } catch {
    /* storage unavailable */
  }
}

function hydrateSetFromStorage(key, target) {
  const raw = storageGet(key);
  if (!raw) return;
  try {
    const arr = JSON.parse(raw);
    if (Array.isArray(arr)) for (const v of arr) target.add(String(v));
  } catch {
    /* malformed value: ignore */
  }
}

function persistClosedPods() {
  storageSet("ratchet.closedPods", JSON.stringify([...state.closedPods]));
}

function persistOpenThoughts() {
  storageSet("ratchet.openThoughts", JSON.stringify([...state.openThoughts].slice(-100)));
}

function persistOpenGroups() {
  storageSet("ratchet.openGroups", JSON.stringify([...state.openGroups].slice(-100)));
}

function persistTallDrawers() {
  storageSet("ratchet.turnDrawersTall", state.tallDrawers ? "1" : "0");
}

function isErrorLogEntry(l) {
  return Boolean(l && l.level === "error");
}

function errorLogEntryKey(l) {
  if (!l) return "";
  return `${l.time || ""}|${l.id != null ? l.id : ""}|${l.source || ""}|${l.message || ""}`;
}

function persistReadErrorLogs() {
  storageSet("ratchet.readErrorLogs", JSON.stringify([...state.readErrorLogKeys].slice(-250)));
}

function markAllErrorLogsRead() {
  let changed = false;
  for (const l of state.logs || []) {
    if (!isErrorLogEntry(l)) continue;
    const k = errorLogEntryKey(l);
    if (k && !state.readErrorLogKeys.has(k)) {
      state.readErrorLogKeys.add(k);
      changed = true;
    }
  }
  state.unreadErrors = 0;
  if (changed) persistReadErrorLogs();
}

function unreadErrorCount() {
  let n = 0;
  for (const l of state.logs || []) {
    if (isErrorLogEntry(l) && !state.readErrorLogKeys.has(errorLogEntryKey(l))) {
      n += 1;
    }
  }
  return n;
}

function hydrateComposerDrafts() {
  const raw = storageGet("ratchet.composerDrafts");
  if (!raw) return;
  try {
    const obj = JSON.parse(raw);
    if (obj && typeof obj === "object" && !Array.isArray(obj)) {
      for (const [k, v] of Object.entries(obj)) {
        if (typeof v === "string" && v) state.composerDrafts.set(k, v);
      }
    }
  } catch {
    /* malformed value: ignore */
  }
}

function persistComposerDrafts() {
  const obj = {};
  for (const [k, v] of state.composerDrafts) {
    if (typeof v === "string" && v) obj[k] = v; // omit empty entries so storage stays tiny
  }
  storageSet("ratchet.composerDrafts", JSON.stringify(obj));
}

function persistSelectedBot() {
  if (state.selectedBotId) storageSet("ratchet.selectedBotId", state.selectedBotId);
  else storageRemove("ratchet.selectedBotId");
}

// /workspace side panel view preference (backwards-compatible with the old
// "ratchet.filesPaneOpen" boolean flag).
function workspaceViewInitial() {
  const v = storageGet("ratchet.workspaceView");
  if (v === "hidden" || v === "files" || v === "terminal" || v === "split" || v === "preview") return v;
  if (storageGet("ratchet.filesPaneOpen") === "0") return "hidden";
  return "files";
}
function persistWorkspaceView() {
  storageSet("ratchet.workspaceView", state.workspaceView);
}

function workspacePrimaryPaneInitial(initialView) {
  const v = storageGet("ratchet.workspacePrimaryPane");
  if (v === "files" || v === "terminal") return v;
  return initialView === "terminal" ? "terminal" : "files";
}
function persistWorkspacePrimaryPane() {
  storageSet("ratchet.workspacePrimaryPane", state.workspacePrimaryPane);
}

function workspaceSplitOrientationInitial() {
  const v = storageGet("ratchet.workspaceSplitOrientation");
  return v === "vertical" ? "vertical" : "horizontal";
}
function persistWorkspaceSplitOrientation() {
  storageSet("ratchet.workspaceSplitOrientation", state.workspaceSplitOrientation);
}

function workspaceSplitRatioInitial() {
  const v = storageGet("ratchet.workspaceSplitRatio");
  if (v === null || v === "") return null;
  const n = parseFloat(v);
  return Number.isFinite(n) && n >= 0.1 && n <= 0.9 ? Math.min(0.85, Math.max(0.15, n)) : null;
}

// Custom splitter width (integer pixels, or null when the user hasn't set one).
function workspaceSplitPxInitial() {
  const v = storageGet("ratchet.workspaceSplitPx");
  if (v === null || v === "") return null;
  const n = parseInt(v, 10);
  return Number.isFinite(n) && n > 0 ? n : null;
}

function workspaceTreePxInitial() {
  const v = storageGet("ratchet.workspaceTreePx");
  if (v === null || v === "") return null;
  const n = parseInt(v, 10);
  return Number.isFinite(n) && n >= WS_TREE_MIN_PX ? n : null;
}

// Restore persisted UI state on startup.
hydrateSetFromStorage("ratchet.closedPods", state.closedPods);
hydrateSetFromStorage("ratchet.openThoughts", state.openThoughts);
hydrateSetFromStorage("ratchet.openGroups", state.openGroups);
hydrateSetFromStorage("ratchet.readErrorLogs", state.readErrorLogKeys);
state.tallDrawers = storageGet("ratchet.turnDrawersTall") === "1";
hydrateComposerDrafts();
hydrateUnreadState();

function activePodBots(pod) {
  return (pod && Array.isArray(pod.bots) ? pod.bots : []).filter((b) => !b.archived);
}
function archivedPodBots(pod) {
  return (pod && Array.isArray(pod.bots) ? pod.bots : []).filter((b) => Boolean(b.archived));
}

// ---- Tasks (kind === "task") are nested under their parent's `tasks[]`. ----

function isTaskBot(b) {
  return Boolean(b && b.kind === "task");
}
function nestedTasks(bot) {
  return bot && Array.isArray(bot.tasks) ? bot.tasks : [];
}
function openTasksOf(bot) {
  return nestedTasks(bot).filter((t) => t.task_status !== "closed");
}
function closedTasksOf(bot) {
  return nestedTasks(bot).filter((t) => t.task_status === "closed");
}
function taskTitle(t) {
  const s = String((t && t.task_title) || "").trim();
  if (s) return s;
  return "Task #" + (t && t.task_seq ? t.task_seq : "");
}
// Human label for any bot or task: task title (falling back to Task #<seq>) for
// tasks, display name (falling back to the internal name) for real bots.
function botLabel(b) {
  if (!b) return "";
  if (isTaskBot(b)) return taskTitle(b);
  return b.display_name || b.name || "";
}

function selectedBot() {
  if (!state.selectedBotId) return null;
  const b = findBot(state.selectedBotId);
  if (!b || b.archived) return null;
  // A task is selectable only while its parent is active (not archived).
  if (isTaskBot(b)) {
    const parent = findParentBot(b.id);
    if (!parent || parent.archived) return null;
  }
  return b;
}
function selectedPod() {
  const bot = selectedBot();
  if (bot) return state.pods.find((p) => p.id === bot.pod_id) || null;
  if (state.selectedLockedPodId) {
    const lp = state.pods.find((p) => p.id === state.selectedLockedPodId);
    if (lp && isPodLocked(lp)) return lp;
  }
  return null;
}
// Unified lookup across real bots AND their nested tasks. Safe for drag-reorder,
// pod-bot management and bot-pickers because those paths filter on `isTaskBot`.
function findBot(id) {
  if (!id) return null;
  for (const p of state.pods) {
    for (const b of p.bots || []) {
      if (b.id === id) return b;
      const t = nestedTasks(b).find((x) => x.id === id);
      if (t) return t;
    }
  }
  return null;
}
function findParentBot(taskId) {
  const t = findBot(taskId);
  if (!t || !isTaskBot(t)) return null;
  for (const p of state.pods) {
    const b = (p.bots || []).find((x) => x.id === t.parent_bot_id);
    if (b) return b;
  }
  return null;
}
function findPodForBot(botId) {
  for (const p of state.pods) {
    for (const b of p.bots || []) {
      if (b.id === botId) return p;
      if (nestedTasks(b).some((x) => x.id === botId)) return p;
    }
  }
  return null;
}
function getThread(botId) {
  if (!state.threads.has(botId)) {
    state.threads.set(botId, {
      messages: [],
      checkpoints: [],
      pausedEvents: [],
      beforeSeq: 0,
      hasMore: false,
      loaded: false,
      loading: false,
    });
  }
  return state.threads.get(botId);
}
function botStateOf(bot) {
  return state.botStates.get(bot.id) || { state: bot.state, current_activity: bot.current_activity };
}
function isBotActive(bot) {
  const s = botStateOf(bot).state;
  return s === "thinking" || s === "running_tool" || s === "compacting";
}

function getStream(botId) {
  return state.streams.get(botId) || null;
}

// Race-free bot state merge. `seq` is one per-Engine monotonic uint64 counter
// shared across bot_state, token_delta, reasoning_delta and live snapshots, so
// an older GET /api/pods response can never clobber a newer SSE event.
function applyBotState(botId, nextState, nextActivity, nextSeq) {
  const inSeq = Number(nextSeq) || 0;
  const prev = state.botStates.get(botId);
  if (prev && prev.seq && (!inSeq || inSeq < prev.seq || (prev.optimistic && inSeq <= prev.seq))) {
    // Do NOT overwrite: this is an older/unknown-seq event.
  } else {
    state.botStates.set(botId, {
      state: nextState,
      current_activity: nextActivity || "",
      seq: inSeq || (prev ? prev.seq || 0 : 0),
    });
  }
  if (nextState !== "thinking") {
    const stream = state.streams.get(botId);
    if (stream && (!stream.seq || !inSeq || inSeq >= stream.seq)) {
      state.streams.delete(botId);
    }
  }
}

// Settle a stuck client-side busy state to sleeping after a terminal message
// (final assistant reply, error notice, or completed/closed task_event). It
// preserves the current seq (dropping the optimistic flag) so any later real
// bot_state with a higher seq still applies cleanly, and it only touches
// thinking/running_tool — never compacting, waiting_input or paused_hops.
function settleBotToSleeping(botId) {
  const prev = state.botStates.get(botId);
  if (!prev) return;
  const busy = prev.state === "thinking" || prev.state === "running_tool";
  if (!busy) return;
  state.botStates.set(botId, {
    state: "sleeping",
    current_activity: "",
    seq: prev.seq || 0,
  });
}

function touchBotActivity(botId) {
  if (!botId) return;
  state.botLastActivity.set(botId, Date.now());
}

function anyBotBusy() {
  for (const st of state.botStates.values()) {
    if (st && (st.state === "thinking" || st.state === "running_tool" || st.state === "compacting")) return true;
  }
  return false;
}

// True when at least one bot appears to be thinking but has had zero SSE
// activity for the stuck threshold (e.g. optimistic thinking after Send, or a
// missed bot_state: sleeping).
function anyBotStuckThinking() {
  const now = Date.now();
  for (const [botId, st] of state.botStates) {
    if (!st || st.state !== "thinking") continue;
    const last = state.botLastActivity.get(botId) || 0;
    if (last === 0 || now - last >= STUCK_THINKING_ACTIVITY_MS) return true;
  }
  return false;
}

// Throttled reconciliation: refreshPods() re-reads authoritative bot state from
// the server, so it must never be spammed (only fires while a bot looks busy or
// stuck, and at most once per RECONCILE_THROTTLE_MS).
const RECONCILE_THROTTLE_MS = 10000;
const STUCK_THINKING_ACTIVITY_MS = 15000;
let lastReconcileAt = 0;
function reconcileBotStates() {
  const now = Date.now();
  if (now - lastReconcileAt < RECONCILE_THROTTLE_MS) return;
  lastReconcileAt = now;
  void refreshPods();
}

function getOrCreateStream(botId) {
  let stream = state.streams.get(botId);
  if (!stream) {
    const thread = getThread(botId);
    stream = {
      botId,
      content: "",
      reasoning: "",
      seq: 0,
      hydrated: Boolean(thread.loaded && !thread.loading),
      pendingDeltas: [],
    };
    state.streams.set(botId, stream);
  }
  return stream;
}

function getAttachments(botId) {
  if (!state.pendingAttachments.has(botId)) state.pendingAttachments.set(botId, []);
  return state.pendingAttachments.get(botId);
}

// ---------------------------------------------------------------------------
// API helper
// ---------------------------------------------------------------------------

async function api(path, opts = {}) {
  const init = { method: opts.method || "GET", headers: {} };
  if (opts.body !== undefined) {
    init.headers["Content-Type"] = "application/json";
    init.body = JSON.stringify(opts.body);
  }
  const res = await fetch(path, init);
  const text = await res.text();
  if (!res.ok) {
    if (res.status === 401) {
      let bodyAuthFido = false;
      if (text) {
        try {
          const j = JSON.parse(text);
          if (j && typeof j === "object") bodyAuthFido = j.auth_mode === "fido";
        } catch {
          /* not json */
        }
      }
      if (bodyAuthFido || state.authMode === "fido") {
        redirectToFidoLogin();
      } else {
        markSessionExpired();
      }
    }
    let msg = `${res.status} ${res.statusText}`;
    if (text) {
      try {
        const j = JSON.parse(text);
        if (j && typeof j === "object") msg = j.error || j.message || msg;
      } catch {
        /* not json */
      }
    }
    const err = new Error(msg);
    err.status = res.status;
    throw err;
  }
  if (!text) return null;
  try {
    return JSON.parse(text);
  } catch {
    return text;
  }
}

// In fido auth mode a 401 means the login session expired (or never existed);
// bounce to the built-in passkey login page and remember where we were headed.
function redirectToFidoLogin() {
  if (location.pathname === "/login" || location.pathname === "/login/") return;
  const next = encodeURIComponent(location.pathname + location.search + location.hash);
  location.replace(`/login?next=${next}`);
}

function toast(msg, kind = "") {
  const root = $("#toast-root");
  const el = document.createElement("div");
  el.className = `toast ${kind}`;
  el.textContent = msg;
  root.appendChild(el);
  setTimeout(() => el.remove(), 5000);
}

// ---------------------------------------------------------------------------
// Time / text helpers
// ---------------------------------------------------------------------------

function fmtTime(iso) {
  if (!iso) return "";
  const d = new Date(iso);
  if (isNaN(d)) return "";
  return d.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
}
function fmtShortWhen(iso) {
  if (!iso) return "";
  const d = new Date(iso);
  if (isNaN(d)) return "";
  const now = new Date();
  const sameDay =
    d.getFullYear() === now.getFullYear() &&
    d.getMonth() === now.getMonth() &&
    d.getDate() === now.getDate();
  if (sameDay) {
    return d.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
  }
  const sameYear = d.getFullYear() === now.getFullYear();
  return d.toLocaleString(
    [],
    sameYear
      ? { month: "short", day: "numeric", hour: "numeric", minute: "2-digit" }
      : { year: "numeric", month: "short", day: "numeric", hour: "numeric", minute: "2-digit" }
  );
}
function fmtDate(iso) {
  if (!iso) return "—";
  const d = new Date(iso);
  if (isNaN(d)) return String(iso);
  return d.toLocaleString([], { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
}
function fmtFullWhen(iso) {
  if (!iso) return "";
  const d = new Date(iso);
  if (isNaN(d)) return "";
  return d.toLocaleString();
}

// Compact elapsed time for the turn-nav HUD flash ("5m12s ago", "2h04m ago").
function fmtTurnElapsedAgo(iso) {
  if (!iso) return "";
  const ts = Date.parse(iso);
  if (!Number.isFinite(ts)) return "";
  const sec = Math.max(0, Math.floor((Date.now() - ts) / 1000));
  if (sec < 60) return `${sec}s ago`;
  if (sec < 3600) return `${Math.floor(sec / 60)}m${String(sec % 60).padStart(2, "0")}s ago`;
  if (sec < 86400) return `${Math.floor(sec / 3600)}h${String(Math.floor((sec % 3600) / 60)).padStart(2, "0")}m ago`;
  return `${Math.floor(sec / 86400)}d${String(Math.floor((sec % 86400) / 3600)).padStart(2, "0")}h ago`;
}

// Human-friendly CPU percentage (drops trailing noise below 10%).
function fmtCPU(pct) {
  if (pct == null || isNaN(pct)) return "0%";
  if (pct >= 10) return Math.round(pct) + "%";
  if (pct >= 0.1) return pct.toFixed(1) + "%";
  return "0%";
}

// Human-friendly byte count (B / KB / MB / GB / TB).
function fmtBytes(b) {
  if (b == null || isNaN(b) || b < 0) return "0 B";
  const units = ["B", "KB", "MB", "GB", "TB"];
  let v = b;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  const rounded = v >= 100 ? Math.round(v) : v >= 10 ? Math.round(v * 10) / 10 : Math.round(v * 100) / 100;
  return `${rounded} ${units[i]}`;
}
function objToKV(obj) {
  return Object.entries(obj || {})
    .map(([k, v]) => `${k}=${v}`)
    .join("\n");
}
function kvToObj(text) {
  const out = {};
  for (const line of String(text || "").split("\n")) {
    const t = line.trim();
    if (!t || t.startsWith("#")) continue;
    const i = t.indexOf("=");
    if (i <= 0) continue;
    const k = t.slice(0, i).trim();
    const v = t.slice(i + 1).trim();
    if (k) out[k] = v;
  }
  return out;
}
function prettyArgs(args) {
  if (!args) return "";
  try {
    return JSON.stringify(JSON.parse(args), null, 2);
  } catch {
    return args;
  }
}

// unwrapEventContent strips the internal <event ...>...</event> XML envelope
// stored for LLM prompt construction so humans read the clean message body.
function unwrapEventContent(text) {
  const s = String(text ?? "");
  const m = s.match(/^\s*<event\b[^>]*>([\s\S]*?)<\/event>\s*$/);
  if (!m) return s;
  return m[1]
    .replace(/&quot;/g, '"')
    .replace(/&apos;/g, "'")
    .replace(/&lt;/g, "<")
    .replace(/&gt;/g, ">")
    .replace(/&amp;/g, "&");
}

// Extract a single attribute from an <event ...> envelope (e.g. interview_id).
function extractEventAttr(text, name) {
  const s = String(text ?? "");
  const re = new RegExp(`<event\\b[^>]*\\b${name}\\s*=\\s*["']([^"']+)["']`, "i");
  const m = s.match(re);
  return m ? m[1] : null;
}

// ---------------------------------------------------------------------------
// 2. Markdown + Mermaid + inline SVG + workspace images
// ---------------------------------------------------------------------------

function sanitizeURL(href) {
  const u = String(href || "").trim();
  const lower = u.toLowerCase().replace(/[\u0000-\u0020]/g, "");
  if (!lower) return "";
  if (lower.startsWith("javascript:") || lower.startsWith("vbscript:") || lower.startsWith("data:text/html")) return "";
  if (lower.startsWith("data:") && !/^data:image\/(png|jpe?g|gif|webp|svg\+xml|bmp|avif|ico)/.test(lower)) return "";
  return u;
}
function sanitizeImageSrc(href) {
  const u = String(href || "").trim();
  const lower = u.toLowerCase().replace(/[\u0000-\u0020]/g, "");
  if (!lower) return "";
  if (lower.startsWith("javascript:") || lower.startsWith("vbscript:") || lower.startsWith("data:text/html")) return "";
  if (lower.startsWith("data:") && !/^data:image\//.test(lower)) return "";
  return u;
}

// True when `href` points at this app's own /workspace tree (so we can open it in the File Viewer).
function isWorkspacePath(href) {
  const s = String(href || "").trim();
  if (!s) return false;
  try {
    const u = new URL(s, location.origin);
    if (u.origin !== location.origin) return false;
    return u.pathname === "/workspace" || u.pathname.startsWith("/workspace/");
  } catch {
    return false;
  }
}

function decodeBasicEntities(s) {
  return String(s ?? "")
    .replace(/&amp;/gi, "&")
    .replace(/&lt;/gi, "<")
    .replace(/&gt;/gi, ">")
    .replace(/&quot;/gi, '"')
    .replace(/&#39;|&apos;/gi, "'");
}

function extractInlinePlainText(tokens) {
  if (!Array.isArray(tokens)) return "";
  let out = "";
  for (const t of tokens) {
    if (!t || t.type === "html") continue;
    if (Array.isArray(t.tokens) && t.tokens.length > 0) {
      out += extractInlinePlainText(t.tokens);
    } else if (typeof t.text === "string") {
      out += t.text;
    }
  }
  return out;
}

// GitHub-style heading slug body restricted strictly to `[a-z0-9-]` (empty if no ASCII alphanumerics).
function slugifyHeadingRaw(text) {
  return decodeBasicEntities(String(text ?? ""))
    .normalize("NFKD")
    .replace(/[\u0300-\u036f]/g, "")
    .toLowerCase()
    .trim()
    .replace(/[^a-z0-9\s_-]/g, "")
    .replace(/[\s_-]+/g, "-")
    .replace(/^-+|-+$/g, "");
}

function slugifyHeading(text) {
  return slugifyHeadingRaw(text) || "section";
}

function createHeadingSlugger() {
  const counts = new Map();
  const used = new Set();
  return function nextSlug(rawText) {
    const base = slugifyHeading(rawText);
    if (!counts.has(base) && !used.has(base)) {
      counts.set(base, 0);
      used.add(base);
      return base;
    }
    let n = (counts.get(base) || 0) + 1;
    while (used.has(`${base}-${n}`)) n += 1;
    counts.set(base, n);
    const slug = `${base}-${n}`;
    used.add(slug);
    return slug;
  };
}

let activeHeadingSlugger = null;

function renderHeadingHTML(depth, innerHTML, plainText, slugger) {
  const level = Math.min(6, Math.max(1, Number(depth) || 1));
  const slug = slugger ? slugger(plainText) : slugifyHeading(plainText);
  const label = String(plainText || "").trim() || slug;
  return `<h${level} class="md-heading" data-md-slug="${escAttr(slug)}">${innerHTML}<a class="md-heading-anchor" href="#${escAttr(slug)}" data-md-permalink="${escAttr(slug)}" aria-label="${escAttr(`Permalink to ${label}`)}" title="Permalink to section">#</a></h${level}>\n`;
}

function normalizeAnchorInput(raw) {
  let s = String(raw ?? "").trim();
  if (!s) return "";
  s = s.replace(/^#+/, "").trim();
  if (!s) return "";
  try {
    s = decodeURIComponent(s);
  } catch {
    /* keep raw when percent sequence is incomplete */
  }
  return s.replace(/^#+/, "").trim();
}

function findHeadingByAnchor(container, rawAnchor) {
  if (!container) return null;
  const cleaned = normalizeAnchorInput(rawAnchor);
  if (!cleaned) return null;
  const headings = [...container.querySelectorAll("h1, h2, h3, h4, h5, h6")];
  if (!headings.length) return null;

  const lower = cleaned.toLowerCase();
  // 1. Exact slug / id match (preserves deduplicated suffixes like `heading-1`, `heading-2`).
  for (const h of headings) {
    const id = (h.dataset.mdSlug || h.id || "").toLowerCase();
    if (id && id === lower) return h;
  }

  // 2. Slugified `anchor` text match (e.g. `anchor: "Getting Started"` -> `getting-started`).
  const targetSlug = slugifyHeadingRaw(cleaned);
  if (targetSlug) {
    for (const h of headings) {
      const id = (h.dataset.mdSlug || h.id || "").toLowerCase();
      if (id && id === targetSlug) return h;
    }
  }

  // 3. Kebab-tolerant fallback (e.g. `1-2-overview` vs `12-overview`) or plain-text match.
  const compactTarget = targetSlug ? targetSlug.replace(/-/g, "") : "";
  for (const h of headings) {
    const id = (h.dataset.mdSlug || h.id || "").toLowerCase();
    if (compactTarget && id && id.replace(/-/g, "") === compactTarget) return h;
    const clone = h.cloneNode(true);
    for (const a of clone.querySelectorAll(".md-heading-anchor")) a.remove();
    if (clone.textContent.trim().toLowerCase() === lower) return h;
  }
  return null;
}

function flashTargetElement(el) {
  if (!el) return;
  if (el._targetFlashTimer) {
    clearTimeout(el._targetFlashTimer);
    el._targetFlashTimer = null;
  }
  el.classList.remove("target-flash");
  // Force reflow so re-targeting the same heading or line replays the animation.
  void el.offsetWidth;
  el.classList.add("target-flash");
  el._targetFlashTimer = setTimeout(() => {
    el.classList.remove("target-flash");
    el._targetFlashTimer = null;
  }, 1400);
}

function scrollAndFlashHeading(headingEl) {
  if (!headingEl) return;
  if (typeof headingEl.scrollIntoView === "function") {
    headingEl.scrollIntoView({ block: "start" });
  }
  flashTargetElement(headingEl);
}

function copyPermalinkBestEffort(linkText) {
  if (!linkText) return;
  if (navigator.clipboard && typeof navigator.clipboard.writeText === "function") {
    navigator.clipboard
      .writeText(linkText)
      .then(() => toast(`Copied ${linkText}`, "ok"))
      .catch(() => {});
  }
}

function splitShowFilePathTarget(rawPath, startLine = 0, endLine = 0, anchor = "") {
  let path = String(rawPath || "").trim();
  let sl = Number(startLine) || 0;
  let el = Number(endLine) || 0;
  let anc = normalizeAnchorInput(anchor || "");
  const hashIdx = path.indexOf("#");
  if (hashIdx > 0) {
    const frag = path.slice(hashIdx + 1).trim();
    path = path.slice(0, hashIdx).trim();
    if (frag) {
      const lm = frag.match(/^L(\d+)(?:-L?(\d+))?$/i);
      if (lm) {
        if (!sl) {
          sl = parseInt(lm[1], 10) || 0;
          if (!el && lm[2]) el = parseInt(lm[2], 10) || 0;
        }
      } else if (!anc) {
        anc = normalizeAnchorInput(frag);
      }
    }
  }
  if (sl > 0 && el < sl) el = sl;
  if (sl <= 0) {
    sl = 0;
    el = 0;
  }
  return { path, startLine: sl, endLine: el, anchor: anc };
}

// Parse a /workspace link (or path) into { path, startLine, endLine, anchor }.
// Supports `#L42`, `#L42-L55`, `#42`, `:42` / `:42-55` suffixes, and `#section-slug` heading anchors.
function parseWorkspaceHref(href) {
  const raw = String(href || "").trim();
  if (!raw) return null;
  let u;
  try {
    u = new URL(raw, location.origin);
  } catch {
    return null;
  }
  if (u.origin !== location.origin) return null;
  let path = u.pathname;
  if (path !== "/workspace" && !path.startsWith("/workspace/")) return null;
  let startLine = 0;
  let endLine = 0;
  let anchor = "";
  const hash = u.hash || "";
  const hm = hash.match(/^#?L?(\d+)(?:-L?(\d+))?$/i);
  if (hm) {
    startLine = parseInt(hm[1], 10) || 0;
    endLine = hm[2] ? parseInt(hm[2], 10) || 0 : 0;
  } else {
    if (hash && hash.length > 1) {
      anchor = normalizeAnchorInput(hash);
    }
    const pm = path.match(/^(.*):(\d+)(?:-(\d+))?$/);
    if (pm) {
      path = pm[1];
      startLine = parseInt(pm[2], 10) || 0;
      endLine = pm[3] ? parseInt(pm[3], 10) || 0 : 0;
    }
  }
  return { path: path || "/workspace", startLine, endLine: endLine || startLine, anchor };
}

function configureMarkdown() {
  if (!window.marked) return;
  const renderer = new window.marked.Renderer();
  // Escape every raw HTML token so untrusted web_fetch content can never run scripts.
  renderer.html = function (token) {
    return esc(token && (token.text ?? token.raw) || "");
  };
  renderer.heading = function (token) {
    const inner = this.parser.parseInline(token.tokens || []);
    const plain = token && Array.isArray(token.tokens) ? extractInlinePlainText(token.tokens) : (token && token.text) || "";
    return renderHeadingHTML(token && token.depth, inner, plain, activeHeadingSlugger);
  };
  renderer.link = function (token) {
    const href = sanitizeURL(token.href);
    const text = this.parser.parseInline(token.tokens || []);
    if (!href) return text;
    const title = token.title ? ` title="${escAttr(token.title)}"` : "";
    if (isWorkspacePath(href) || (href.startsWith("#") && !href.startsWith("#/"))) {
      // Keep workspace links and in-document #anchor links in-app (no new tab):
      // the global click listener opens/scrolls them without clobbering #/bot/<id>.
      return `<a href="${escAttr(href)}"${title}>${text}</a>`;
    }
    return `<a href="${escAttr(href)}"${title} target="_blank" rel="noopener noreferrer">${text}</a>`;
  };
  renderer.image = function (token) {
    const src = sanitizeImageSrc(token.href);
    const alt = esc(token.text || "");
    if (!src) return alt ? `<span class="md-image-missing">${alt}</span>` : "";
    return `<img src="${escAttr(src)}" alt="${alt}" loading="lazy">`;
  };
  window.marked.use({ gfm: true, breaks: false, renderer });
}

function configureMermaid() {
  if (!window.mermaid) return;
  window.mermaid.initialize({
    startOnLoad: false,
    securityLevel: "strict",
    theme: "dark",
    themeVariables: {
      darkMode: true,
      background: "#10141d",
      primaryColor: "#1c2839",
      primaryTextColor: "#e6edf3",
      primaryBorderColor: "#3b82f6",
      lineColor: "#6e829e",
    },
  });
}

function renderMarkdown(text) {
  const s = String(text ?? "");
  if (!s.trim()) return "";
  const prevSlugger = activeHeadingSlugger;
  activeHeadingSlugger = createHeadingSlugger();
  try {
    if (window.marked) {
      try {
        return window.marked.parse(s);
      } catch {
        /* fall through to the safe fallback */
      }
    }
    return mdFallback(s, activeHeadingSlugger);
  } finally {
    activeHeadingSlugger = prevSlugger;
  }
}

// Minimal XSS-safe fallback used only if the marked bundle is unavailable.
function mdFallback(text, slugger) {
  if (!text) return "";
  const inline = (s) => {
    s = esc(s);
    s = s.replace(/`([^`]+)`/g, (_m, c) => `<code>${c}</code>`);
    s = s.replace(/\*\*([^*]+)\*\*/g, "<strong>$1</strong>");
    s = s.replace(/\*([^*]+)\*/g, "<em>$1</em>");
    return s;
  };
  return String(text)
    .split("\n")
    .map((line) => {
      const trimmed = line.trim();
      const hm = trimmed.match(/^(#{1,6})\s+(.+?)\s*#*$/);
      if (hm) return renderHeadingHTML(hm[1].length, inline(hm[2]), hm[2], slugger);
      return /^[-*+]\s+/.test(trimmed)
        ? `<li>${inline(trimmed.replace(/^[-*+]\s+/, ""))}</li>`
        : `<p>${inline(line)}</p>`;
    })
    .join("");
}

// ---- GitHub-style alerts (`> [!NOTE]`, `> [!TIP]`, …) ----------------------

const ALERT_TYPES = {
  NOTE: { cls: "note", icon: "ⓘ", title: "Note" },
  TIP: { cls: "tip", icon: "💡", title: "Tip" },
  IMPORTANT: { cls: "important", icon: "⚠", title: "Important" },
  WARNING: { cls: "warning", icon: "⚠", title: "Warning" },
  CAUTION: { cls: "caution", icon: "🛑", title: "Caution" },
};

function processAlerts(root) {
  for (const bq of [...root.querySelectorAll("blockquote")]) {
    const p = bq.querySelector(":scope > p");
    if (!p) continue;
    const raw = p.innerHTML;
    const m = raw.match(/^\s*\[!(NOTE|TIP|IMPORTANT|WARNING|CAUTION)\]\s*(?:<br\s*\/?>\s*)?([\s\S]*)$/i);
    if (!m) continue;
    const cfg = ALERT_TYPES[m[1].toUpperCase()];
    if (!cfg) continue;
    const body = (m[2] || "").replace(/^(<br\s*\/?>\s*)+/, "");
    const extra = [];
    let after = false;
    for (const c of [...bq.children]) {
      if (c === p) {
        after = true;
        continue;
      }
      if (after) extra.push(c.outerHTML);
    }
    const div = document.createElement("div");
    div.className = `md-alert ${cfg.cls}`;
    div.innerHTML = `<div class="md-alert-head"><span class="md-alert-icon">${cfg.icon}</span><span class="md-alert-title">${esc(cfg.title)}</span></div><div class="md-alert-body">${body}${extra.join("")}</div>`;
    bq.replaceWith(div);
  }
}

// ---- Code blocks: header strip + copy, syntax highlighting, Mermaid & SVG ---

const HIGHLIGHT_MAX_CHARS = 250000;
const HIGHLIGHT_MAX_LINE_CHARS = 4000;
const highlightedFileCache = new Map(); // `${lang}\0${normalized}` -> string[]

const CODE_EXT_LANG = {
  js: "javascript",
  mjs: "javascript",
  cjs: "javascript",
  jsx: "javascript",
  ts: "typescript",
  mts: "typescript",
  cts: "typescript",
  tsx: "typescript",
  go: "go",
  py: "python",
  pyi: "python",
  pyw: "python",
  rs: "rust",
  c: "c",
  h: "c",
  cc: "cpp",
  cpp: "cpp",
  cxx: "cpp",
  hh: "cpp",
  hpp: "cpp",
  hxx: "cpp",
  cu: "cpp",
  cuh: "cpp",
  cs: "csharp",
  java: "java",
  kt: "kotlin",
  kts: "kotlin",
  swift: "swift",
  m: "objectivec",
  mm: "objectivec",
  rb: "ruby",
  gemspec: "ruby",
  php: "php",
  phtml: "php",
  pl: "perl",
  pm: "perl",
  lua: "lua",
  r: "r",
  sh: "bash",
  bash: "bash",
  zsh: "bash",
  ksh: "bash",
  ash: "bash",
  sql: "sql",
  ddl: "sql",
  dml: "sql",
  json: "json",
  jsonc: "json",
  json5: "json",
  webmanifest: "json",
  ipynb: "json",
  yml: "yaml",
  yaml: "yaml",
  toml: "ini",
  ini: "ini",
  cfg: "ini",
  conf: "ini",
  properties: "ini",
  service: "ini",
  socket: "ini",
  timer: "ini",
  desktop: "ini",
  xml: "xml",
  html: "xml",
  htm: "xml",
  xhtml: "xml",
  svg: "xml",
  plist: "xml",
  csproj: "xml",
  xsl: "xml",
  xslt: "xml",
  vue: "xml",
  svelte: "xml",
  css: "css",
  scss: "scss",
  less: "less",
  md: "markdown",
  markdown: "markdown",
  mdx: "markdown",
  diff: "diff",
  patch: "diff",
  graphql: "graphql",
  gql: "graphql",
  nix: "nix",
  mk: "makefile",
  just: "makefile",
  dockerfile: "dockerfile",
  wat: "wasm",
  wast: "wasm",
  vb: "vbnet",
  vbs: "vbnet",
};

const CODE_BASENAME_LANG = {
  dockerfile: "dockerfile",
  containerfile: "dockerfile",
  makefile: "makefile",
  gnumakefile: "makefile",
  justfile: "makefile",
  rakefile: "ruby",
  gemfile: "ruby",
  vagrantfile: "ruby",
  "flake.lock": "json",
  "cargo.lock": "ini",
  ".bashrc": "bash",
  ".bash_profile": "bash",
  ".bash_aliases": "bash",
  ".profile": "bash",
  ".zshrc": "bash",
  ".zprofile": "bash",
  ".env": "ini",
  ".editorconfig": "ini",
  ".gitconfig": "ini",
};

const CODE_LANG_LABELS = {
  bash: "Shell",
  c: "C",
  cpp: "C++",
  csharp: "C#",
  css: "CSS",
  diff: "Diff",
  dockerfile: "Dockerfile",
  go: "Go",
  graphql: "GraphQL",
  ini: "INI",
  java: "Java",
  javascript: "JavaScript",
  json: "JSON",
  kotlin: "Kotlin",
  less: "Less",
  lua: "Lua",
  makefile: "Makefile",
  markdown: "Markdown",
  nix: "Nix",
  objectivec: "Objective-C",
  perl: "Perl",
  php: "PHP",
  python: "Python",
  r: "R",
  ruby: "Ruby",
  rust: "Rust",
  scss: "SCSS",
  shell: "Shell",
  sql: "SQL",
  swift: "Swift",
  typescript: "TypeScript",
  vbnet: "VB.NET",
  wasm: "WebAssembly",
  xml: "XML",
  yaml: "YAML",
};

function resolveHljsLanguage(lang) {
  if (!window.hljs || !lang) return "";
  const clean = String(lang).trim().toLowerCase();
  if (!clean || clean === "plaintext" || clean === "text" || clean === "txt") return "";
  if (window.hljs.getLanguage(clean)) return clean;
  const mapped = CODE_EXT_LANG[clean];
  if (mapped && window.hljs.getLanguage(mapped)) return mapped;
  return "";
}

function detectCodeLanguage(filePath, content) {
  if (!window.hljs) return null;
  const rawName = String(filePath || "").split("/").pop() || "";
  const lowerName = rawName.toLowerCase();
  const dot = lowerName.lastIndexOf(".");
  const ext = dot > 0 ? lowerName.slice(dot + 1) : "";

  let lang = "";
  let label = "";
  if (CODE_BASENAME_LANG[lowerName]) {
    lang = CODE_BASENAME_LANG[lowerName];
    if (lowerName === "justfile") label = "Justfile";
    else if (lowerName === "cargo.lock") label = "TOML";
  } else if (lowerName.startsWith("dockerfile.") || lowerName.startsWith("containerfile.")) {
    lang = "dockerfile";
  } else if (lowerName.startsWith(".env.")) {
    lang = "ini";
    label = "Env";
  } else if (ext && CODE_EXT_LANG[ext]) {
    lang = CODE_EXT_LANG[ext];
    if (ext === "toml") label = "TOML";
    else if (ext === "html" || ext === "htm" || ext === "xhtml") label = "HTML";
    else if (ext === "svg") label = "SVG";
    else if (ext === "jsx") label = "JSX";
    else if (ext === "tsx") label = "TSX";
    else if (ext === "just") label = "Justfile";
  } else if (!ext && content) {
    // Fallback to shebang line for extensionless scripts (e.g. scripts/foo).
    const firstLine = String(content).slice(0, 160).split(/\r?\n/, 1)[0] || "";
    if (firstLine.startsWith("#!")) {
      const m = firstLine.match(/\b(python3?|bash|sh|zsh|dash|ash|node|deno|bun|ruby|perl|lua|php)\b/i);
      if (m) {
        const interp = m[1].toLowerCase();
        if (interp.startsWith("python")) lang = "python";
        else if (interp === "node" || interp === "deno" || interp === "bun") lang = "javascript";
        else if (interp === "ruby" || interp === "perl" || interp === "lua" || interp === "php") lang = interp;
        else lang = "bash";
      }
    }
  }

  const resolved = resolveHljsLanguage(lang);
  if (!resolved) return null;
  return { lang: resolved, label: label || CODE_LANG_LABELS[resolved] || resolved.toUpperCase() };
}

// Split highlight.js HTML into one balanced HTML string per line, closing any
// open <span> tags before each newline and reopening them on the next line so
// multi-line comments, strings, and template literals stay intact inside per-line
// `.fv-line` rows.
function splitHighlightedHTMLByLine(html) {
  const lines = [];
  const openTags = [];
  let cur = "";
  const re = /<span\b[^>]*>|<\/span>|\n/g;
  let lastIdx = 0;
  let m;
  while ((m = re.exec(html)) !== null) {
    if (m.index > lastIdx) cur += html.slice(lastIdx, m.index);
    const tok = m[0];
    if (tok === "\n") {
      if (openTags.length) cur += "</span>".repeat(openTags.length);
      lines.push(cur);
      cur = openTags.join("");
    } else if (tok === "</span>") {
      if (openTags.length) {
        openTags.pop();
        cur += tok;
      }
    } else {
      openTags.push(tok);
      cur += tok;
    }
    lastIdx = re.lastIndex;
  }
  if (lastIdx < html.length) cur += html.slice(lastIdx);
  if (openTags.length) cur += "</span>".repeat(openTags.length);
  lines.push(cur);
  return lines;
}

function highlightSourceLines(content, filePath) {
  const normalized = String(content ?? "").replace(/\r\n?/g, "\n");
  const plainLines = normalized.split("\n");
  const detected = detectCodeLanguage(filePath, normalized);
  if (!detected) return { lang: "", label: "", highlighted: false, lines: plainLines };
  if (normalized.length > HIGHLIGHT_MAX_CHARS) {
    return { lang: detected.lang, label: detected.label, highlighted: false, lines: plainLines };
  }
  for (let i = 0; i < plainLines.length; i++) {
    if (plainLines[i].length > HIGHLIGHT_MAX_LINE_CHARS) {
      return { lang: detected.lang, label: detected.label, highlighted: false, lines: plainLines };
    }
  }
  const cacheKey = detected.lang + "\0" + normalized;
  if (highlightedFileCache.has(cacheKey)) {
    const cached = highlightedFileCache.get(cacheKey);
    highlightedFileCache.delete(cacheKey);
    highlightedFileCache.set(cacheKey, cached);
    return { lang: detected.lang, label: detected.label, highlighted: true, lines: cached };
  }
  try {
    const rawHtml = window.hljs.highlight(normalized, { language: detected.lang, ignoreIllegals: true }).value;
    const split = splitHighlightedHTMLByLine(rawHtml);
    if (split.length === plainLines.length) {
      highlightedFileCache.set(cacheKey, split);
      if (highlightedFileCache.size > 8) {
        const oldest = highlightedFileCache.keys().next().value;
        highlightedFileCache.delete(oldest);
      }
      return { lang: detected.lang, label: detected.label, highlighted: true, lines: split };
    }
  } catch {
    /* fall back to escaped plain text */
  }
  return { lang: detected.lang, label: detected.label, highlighted: false, lines: plainLines };
}

function getCodeLang(code) {
  const m = (code.className || "").match(/language-([\w#+\-./]+)/);
  return m ? m[1].toLowerCase() : "";
}

function buildCodeBlock(lang, source) {
  const el = document.createElement("div");
  el.className = "code-block";
  const resolved = resolveHljsLanguage(lang);
  let bodyHTML = esc(source);
  let codeClass = lang ? `language-${escAttr(lang)}` : "";
  if (resolved && source.length <= 100000) {
    try {
      bodyHTML = window.hljs.highlight(source, { language: resolved, ignoreIllegals: true }).value;
      codeClass = codeClass ? `${codeClass} hljs` : "hljs";
    } catch {
      bodyHTML = esc(source);
    }
  }
  el.innerHTML = `
    <div class="code-block-head">
      <span class="code-lang">${esc(lang || "code")}</span>
      <button type="button" class="code-copy" data-action="copy-code" title="Copy code">Copy</button>
    </div>
    <pre><code${codeClass ? ` class="${codeClass}"` : ""}>${bodyHTML}</code></pre>`;
  return el;
}

function buildMermaidCard(source) {
  const el = document.createElement("div");
  el.className = "visual-card mermaid-card";
  el.dataset.mermaid = b64encode(source);
  el.innerHTML = `
    <div class="visual-toolbar">
      <div class="visual-tabs">
        <button type="button" class="visual-tab active" data-action="visual-tab" data-visual-tab="diagram">Diagram</button>
        <button type="button" class="visual-tab" data-action="visual-tab" data-visual-tab="source">Source</button>
      </div>
      <div class="visual-toolbar-actions">
        <button type="button" class="visual-btn" data-action="expand-visual" title="Expand">⛶</button>
        <button type="button" class="visual-btn" data-action="annotate-visual" title="Annotate in Drawing Studio">✏️</button>
        <button type="button" class="visual-btn" data-action="download-svg" title="Download SVG">↓ SVG</button>
      </div>
    </div>
    <div class="visual-body diagram" data-body="diagram">
      <div class="mermaid-render"><div class="visual-loading"><span class="spinner"></span> Rendering diagram…</div></div>
    </div>
    <div class="visual-body source" data-body="source" hidden><pre><code>${esc(source)}</code></pre></div>`;
  return el;
}

function sanitizeSVG(source) {
  try {
    const doc = new DOMParser().parseFromString(String(source), "image/svg+xml");
    if (doc.querySelector("parsererror")) return null;
    const rootEl = doc.documentElement;
    if (!rootEl || rootEl.tagName.toLowerCase() !== "svg") return null;
    const banned = new Set(["script", "foreignobject", "iframe", "object", "embed"]);
    for (const el of [...doc.getElementsByTagName("*")]) {
      const tag = el.tagName.toLowerCase();
      if (banned.has(tag)) {
        el.remove();
        continue;
      }
      for (const attr of [...el.attributes]) {
        const name = attr.name.toLowerCase();
        if (name.startsWith("on")) {
          el.removeAttribute(attr.name);
          continue;
        }
        if ((name === "href" || name === "xlink:href" || name === "src") && /^\s*(javascript:|data:text\/html)/i.test(attr.value)) {
          el.removeAttribute(attr.name);
        }
      }
    }
    rootEl.setAttribute("preserveAspectRatio", rootEl.getAttribute("preserveAspectRatio") || "xMidYMid meet");
    rootEl.setAttribute("width", "100%");
    if (rootEl.getAttribute("viewBox")) rootEl.removeAttribute("height");
    else rootEl.setAttribute("height", "auto");
    const style = rootEl.getAttribute("style") || "";
    rootEl.setAttribute("style", `${style} max-width:100%; height:auto;`);
    return new XMLSerializer().serializeToString(rootEl);
  } catch {
    return null;
  }
}

function sanitizeSVGCached(source) {
  if (!state.svgCache.has(source)) state.svgCache.set(source, sanitizeSVG(source));
  return state.svgCache.get(source);
}

function buildSVGCard(source) {
  const sanitized = sanitizeSVGCached(source);
  const el = document.createElement("div");
  el.className = "visual-card svg-card";
  if (sanitized) el.dataset.svg = b64encode(sanitized);
  const graphic = sanitized ? `<div class="svg-render">${sanitized}</div>` : `<div class="visual-error">Could not parse this SVG.</div>`;
  el.innerHTML = `
    <div class="visual-toolbar">
      <div class="visual-tabs">
        <button type="button" class="visual-tab active" data-action="visual-tab" data-visual-tab="graphic">Graphic</button>
        <button type="button" class="visual-tab" data-action="visual-tab" data-visual-tab="source">Source</button>
      </div>
      <div class="visual-toolbar-actions">
        <button type="button" class="visual-btn" data-action="expand-visual" title="Expand">⛶</button>
        <button type="button" class="visual-btn" data-action="annotate-visual" title="Annotate in Drawing Studio">✏️</button>
        <button type="button" class="visual-btn" data-action="download-svg" title="Download SVG">↓ SVG</button>
      </div>
    </div>
    <div class="visual-body graphic" data-body="graphic">${graphic}</div>
    <div class="visual-body source" data-body="source" hidden><pre><code>${esc(source)}</code></pre></div>`;
  return el;
}

function processCodeBlocks(root) {
  for (const pre of [...root.querySelectorAll("pre")]) {
    const code = pre.querySelector("code");
    if (!code) continue;
    const lang = getCodeLang(code);
    const source = code.textContent;
    if (lang === "mermaid") pre.replaceWith(buildMermaidCard(source));
    else if (lang === "svg") pre.replaceWith(buildSVGCard(source));
    else pre.replaceWith(buildCodeBlock(lang, source));
  }
}

// ---- Images: rewrite workspace paths & wrap in a zoom/annotate figure ------

function resolveImageSrc(src, pod) {
  const s = String(src || "").trim();
  if (!s || !pod) return s;
  if (s.startsWith("/workspace/")) {
    return `/api/pods/${encodeURIComponent(pod.id)}/files?path=${encodeURIComponent(s)}`;
  }
  if (/^(https?:|data:image\/|\/)/i.test(s)) return s;
  const ws = "/workspace/" + s.replace(/^\.\/+/, "");
  return `/api/pods/${encodeURIComponent(pod.id)}/files?path=${encodeURIComponent(ws)}`;
}

function shouldSuppressCaption(alt) {
  const a = String(alt || "").trim();
  if (!a) return true;
  if (["sketch", "image", "attachment"].includes(a.toLowerCase())) return true;
  if (/^[0-9a-f]{8}-.*\.(png|jpe?g|gif|webp|svg)$/i.test(a)) return true;
  return false;
}

function processImages(root, pod) {
  for (const img of [...root.querySelectorAll("img")]) {
    if (img.classList.contains("bot-msg-avatar") || img.closest(".bot-inbound-head")) continue;
    const orig = img.getAttribute("src") || "";
    const resolved = resolveImageSrc(orig, pod);
    if (resolved !== orig) img.setAttribute("src", resolved);
    const fig = document.createElement("figure");
    fig.className = "md-figure";
    img.after(fig);
    fig.appendChild(img);
    const overlay = document.createElement("div");
    overlay.className = "md-figure-overlay";
    overlay.innerHTML = `
      <button type="button" class="md-figure-btn" data-action="zoom-image" data-src="${escAttr(resolved)}" title="Zoom">🔍</button>
      <button type="button" class="md-figure-btn" data-action="annotate-image" data-src="${escAttr(resolved)}" title="Annotate">✏️</button>`;
    fig.appendChild(overlay);
    const alt = img.getAttribute("alt");
    if (alt && !shouldSuppressCaption(alt)) {
      const cap = document.createElement("figcaption");
      cap.textContent = alt;
      fig.appendChild(cap);
    }
  }
}

// ---- Mermaid hydration (async, cached for zero-flicker re-renders) ---------

function paintMermaid(card, svg) {
  const renderEl = card.querySelector(".mermaid-render");
  if (renderEl) renderEl.innerHTML = svg;
  card.dataset.svg = b64encode(svg);
}

function paintMermaidError(card) {
  card.classList.add("mermaid-error");
  const renderEl = card.querySelector(".mermaid-render");
  if (renderEl) renderEl.innerHTML = `<div class="visual-error">Could not render diagram (syntax error) — showing source.</div>`;
  const srcTab = card.querySelector('[data-visual-tab="source"]');
  if (srcTab) switchVisualTab(srcTab);
}

async function renderMermaidCard(card) {
  const source = b64decode(card.dataset.mermaid || "");
  const cached = state.mermaidCache.get(source);
  if (cached === MERMAID_ERROR_SENTINEL) {
    paintMermaidError(card);
    card.dataset.mermaidDone = "1";
    return;
  }
  if (cached) {
    paintMermaid(card, cached);
    card.dataset.mermaidDone = "1";
    return;
  }
  let promise = state.mermaidInflight.get(source);
  if (!promise) {
    promise = window.mermaid
      .render("mmd" + ++mermaidSeq, source)
      .then((r) => {
        const svg = r && r.svg ? r.svg : "";
        if (svg) state.mermaidCache.set(source, svg);
        else state.mermaidCache.set(source, MERMAID_ERROR_SENTINEL);
        return svg;
      })
      .catch(() => {
        state.mermaidCache.set(source, MERMAID_ERROR_SENTINEL);
        return "";
      })
      .finally(() => state.mermaidInflight.delete(source));
    state.mermaidInflight.set(source, promise);
  }
  const svg = await promise;
  if (svg) paintMermaid(card, svg);
  else paintMermaidError(card);
  card.dataset.mermaidDone = "1";
}

async function hydrateMermaid(root) {
  if (!window.mermaid) return;
  const cards = [...root.querySelectorAll(".mermaid-card")];
  // Cached items paint synchronously so already-rendered diagrams never flicker.
  for (const card of cards) {
    if (card.dataset.mermaidDone === "1") continue;
    const source = b64decode(card.dataset.mermaid || "");
    const cached = state.mermaidCache.get(source);
    if (cached === MERMAID_ERROR_SENTINEL) {
      paintMermaidError(card);
      card.dataset.mermaidDone = "1";
    } else if (cached) {
      paintMermaid(card, cached);
      card.dataset.mermaidDone = "1";
    }
  }
  const pending = cards.filter((c) => c.dataset.mermaidDone !== "1");
  await Promise.all(pending.map(renderMermaidCard));
}

// Full post-processing pass over freshly-rendered markdown.
function hydrateVisuals(root, pod) {
  if (!root) return;
  processAlerts(root);
  processCodeBlocks(root);
  processImages(root, pod);
  void hydrateMermaid(root);
}

// ---------------------------------------------------------------------------
// 3. Header & sidebar
// ---------------------------------------------------------------------------

function closePaneMenu(opts = {}) {
  if (!state.paneMenuOpen) return;
  state.paneMenuOpen = false;
  const pop = $("#pane-dropdown-popover");
  const btn = $("#pane-dropdown-btn");
  if (pop) pop.hidden = true;
  if (btn) {
    btn.classList.remove("open");
    btn.setAttribute("aria-expanded", "false");
  }
  popMobileBackLayer("pane-menu", Boolean(opts.fromPopstate));
}

function togglePaneMenu() {
  state.paneMenuOpen = !state.paneMenuOpen;
  if (state.paneMenuOpen) closeUserMenu();
  const pop = $("#pane-dropdown-popover");
  const btn = $("#pane-dropdown-btn");
  if (pop && btn) {
    pop.hidden = !state.paneMenuOpen;
    btn.classList.toggle("open", state.paneMenuOpen);
    btn.setAttribute("aria-expanded", state.paneMenuOpen ? "true" : "false");
  } else {
    renderHeader();
  }
  if (isNarrowWorkspace()) {
    if (state.paneMenuOpen) pushMobileBackLayer("pane-menu");
    else popMobileBackLayer("pane-menu");
  }
}

function closeUserMenu(opts = {}) {
  if (!state.userMenuOpen) return;
  state.userMenuOpen = false;
  const pop = $("#user-menu-popover");
  const btn = $("#user-email-btn");
  if (pop) pop.hidden = true;
  if (btn) {
    btn.classList.remove("open");
    btn.setAttribute("aria-expanded", "false");
  }
  popMobileBackLayer("user-menu", Boolean(opts.fromPopstate));
}

function toggleUserMenu() {
  state.userMenuOpen = !state.userMenuOpen;
  if (state.userMenuOpen) closePaneMenu();
  const pop = $("#user-menu-popover");
  const btn = $("#user-email-btn");
  if (pop && btn) {
    pop.hidden = !state.userMenuOpen;
    btn.classList.toggle("open", state.userMenuOpen);
    btn.setAttribute("aria-expanded", state.userMenuOpen ? "true" : "false");
  } else {
    renderHeader();
  }
  if (isNarrowWorkspace()) {
    if (state.userMenuOpen) pushMobileBackLayer("user-menu");
    else popMobileBackLayer("user-menu");
  }
}

function renderHeader() {
  const me = state.me;
  const userLabel = displayNameForMe(me);
  const admin = isAdmin();
  const errCount = admin ? unreadErrorCount() : 0;
  const vaultReady = Boolean(me && me.has_unlock_factors);
  const fidoMode = state.authMode === "fido";
  const open = Boolean(state.userMenuOpen);
  const collapsed = sidebarCollapsed();
  const bot = selectedBot();
  const pod = bot ? findPodForBot(bot.id) || selectedPod() : selectedPod();
  const locked = Boolean(pod && isPodLocked(pod));
  const botState = bot ? botStateOf(bot).state || "sleeping" : "sleeping";
  const botActive = bot ? isBotActive(bot) : false;
  const sseLabel =
    state.sse === "open" ? "Connected" : state.sse === "connecting" ? "Connecting…" : "Disconnected";
  const imgGenOn = Boolean(me && me.image_gen_enabled);
  const imgGenModel = (me && me.image_gen_model) || "gpt-image-1";
  const sseTitle = `SSE: ${state.sse}\nDefault model: ${(me && me.default_model) || "…"}\nSearXNG: ${me && me.searxng_enabled ? "enabled" : "disabled"}\nVoice STT: ${me && me.stt_enabled ? (me.stt_model || "enabled") : "disabled"}\nPhonon TTS: ${me && me.tts_enabled ? (me.tts_default_voice || "enabled") : "disabled"}\nImage Gen: ${imgGenOn ? imgGenModel : "not configured"}\nVault Security: ${vaultReady ? `${me.webauthn_count} hardware key(s)` : "not configured"}`;
  const taskMenuBtn = bot && isTaskBot(bot)
    ? `<button type="button" class="icon-btn header-bot-menu" data-action="task-menu" data-task-id="${escAttr(bot.id)}" title="Task menu" aria-label="Task menu" aria-haspopup="menu" aria-expanded="false">⋯</button>`
    : "";
  const titleHtml =
    bot && pod
      ? isTaskBot(bot)
        ? `
    <div class="header-bot-title task">
      <button type="button" class="header-breadcrumb-parent" data-action="select-bot" data-bot-id="${escAttr(bot.parent_bot_id || "")}" title="${escAttr("Open parent bot")}">${esc(botLabel(findParentBot(bot.id)) || bot.parent_bot_id || "Parent")}</button>
      <span class="header-title-sep" aria-hidden="true">›</span>
      <span class="header-bot-name">${esc(taskTitle(bot))}</span>
      ${taskStatusPillHTML(bot)}
      ${collapsed ? taskMenuBtn : ""}
      ${bot.task_description ? `<span class="header-bot-desc">${esc(bot.task_description)}</span>` : ""}
    </div>
    ${locked ? "" : renderStatePill(botState, bot)}`
        : `
    <div class="header-bot-title">
      <span class="header-pod-name">${esc(pod.display_name || pod.slug)}</span>
      <span class="header-title-sep" aria-hidden="true">/</span>
      <span class="header-bot-name">${esc(bot.display_name || bot.name)}</span>
      ${collapsed ? `<button type="button" class="icon-btn header-bot-menu" data-action="bot-menu" data-bot-id="${escAttr(bot.id)}" title="${escAttr(`Bot menu (${botLabel(bot)})`)}" aria-label="${escAttr(`Bot menu (${botLabel(bot)})`)}" aria-haspopup="menu" aria-expanded="false">⋯</button>` : ""}
      ${bot.description ? `<span class="header-bot-desc">${esc(bot.description)}</span>` : ""}
    </div>
    ${locked ? "" : renderStatePill(botState, bot)}`
      : !bot && pod && isPodLocked(pod)
        ? `
    <div class="header-bot-title">
      <span class="header-pod-name">${esc(pod.display_name || pod.slug)}</span>
      <span class="header-bot-desc">${POD_LOCKED_EMOJI} Locked</span>
    </div>`
        : "";
  const taskCloseReopenBtn =
    bot && isTaskBot(bot) && !locked
      ? bot.task_status === "closed"
        ? `<button type="button" class="btn small ghost" data-action="task-reopen" data-task-id="${escAttr(bot.id)}">↻ Reopen</button>`
        : `<button type="button" class="btn small" data-action="task-close" data-task-id="${escAttr(bot.id)}">✓ Close</button>`
      : "";
  const threadActionItems =
    bot && pod
      ? [
          taskCloseReopenBtn,
          !isNarrowWorkspace() && activeWorkspaceView() === "hidden" ? renderWsViewPill() : "",
          isNarrowWorkspace() ? renderPaneSwitcher() : "",
          !locked && botActive ? `<button type="button" class="btn danger small" data-action="stop" data-bot-id="${escAttr(bot.id)}">■ Stop</button>` : "",
        ].filter(Boolean)
      : [];
  const threadActionsHtml = threadActionItems.length
    ? `<div class="header-thread-actions">${threadActionItems.join("")}</div>`
    : "";
  const errorBadgeHtml =
    errCount > 0
      ? `
    <button type="button" id="header-error-badge" class="header-error-btn" data-action="open-logs" title="${escAttr(`${errCount} unread system error${errCount === 1 ? "" : "s"} — click to view logs`)}" aria-label="${escAttr(`${errCount} unread system error${errCount === 1 ? "" : "s"}`)}">
      <span class="header-error-dot" aria-hidden="true"></span>
      <span class="header-error-count">${errCount}</span>
      <span class="header-error-label">${errCount === 1 ? "error" : "errors"}</span>
    </button>`
      : "";
  const activeSchedCount = allThreads().reduce((sum, x) => sum + (Number(x.active_schedule_count) || 0), 0);
  const schedulesBadgeHtml =
    activeSchedCount >= 1
      ? `
    <button type="button" id="header-schedules-badge" class="header-schedules-btn" data-action="open-active-schedules" title="${escAttr(`${activeSchedCount} active schedule${activeSchedCount === 1 ? "" : "s"} — click to view or cancel`)}" aria-label="${escAttr(`${activeSchedCount} active schedule${activeSchedCount === 1 ? "" : "s"}`)}">
      <span class="header-schedules-icon" aria-hidden="true">⏱</span>
      <span class="header-schedules-count">${activeSchedCount}</span>
      <span class="header-schedules-label">${activeSchedCount === 1 ? "schedule" : "schedules"}</span>
    </button>`
      : "";
  $("#header").innerHTML = `
    ${titleHtml}
    <div class="header-spacer"></div>
    ${threadActionsHtml}
    ${errorBadgeHtml}
    ${schedulesBadgeHtml}
    <div class="user-menu-wrap">
      <button type="button" id="user-email-btn" class="user-email-btn ${open ? "open" : ""}" data-action="toggle-user-menu" aria-haspopup="menu" aria-expanded="${open}">
        <span class="user-email-text">${esc(userLabel)}</span>
        ${admin ? `<span class="badge role-admin" title="Administrator">Admin</span>` : ""}
        <span class="user-email-caret" aria-hidden="true">▾</span>
      </button>
      <div class="user-menu-popover" id="user-menu-popover" role="menu" ${open ? "" : "hidden"}>
        <button type="button" id="tts-speaking-pill" class="tts-speaking-pill user-menu-tts" data-action="" hidden title=""></button>
        <button type="button" class="user-menu-item" role="menuitem" data-action="open-account-profile">
          <span class="mi-icon" aria-hidden="true">👤</span>
          <span class="mi-text">
            <span class="mi-title">Account Profile</span>
            <span class="mi-sub">${esc(me && me.username ? `@${me.username}${me.email ? " · " + me.email : ""}` : "Display name, email & quotas")}</span>
          </span>
        </button>
        ${admin ? `
        <button type="button" class="user-menu-item" role="menuitem" data-action="open-admin-users">
          <span class="mi-icon" aria-hidden="true">👥</span>
          <span class="mi-text">
            <span class="mi-title">Users &amp; Invites</span>
            <span class="mi-sub">Invite users, manage quotas &amp; recovery links</span>
          </span>
        </button>` : ""}
        <button type="button" class="user-menu-item" role="menuitem" data-action="open-security">
          <span class="mi-icon" aria-hidden="true">${vaultReady ? "🔑" : "🛡"}</span>
          <span class="mi-text">
            <span class="mi-title">Security</span>
            <span class="mi-sub">${vaultReady ? `${me.webauthn_count} hardware key${me.webauthn_count === 1 ? "" : "s"}` : "Vault not configured"}</span>
          </span>
        </button>
        <button type="button" class="user-menu-item" role="menuitem" data-action="open-ssh-access">
          <span class="mi-icon" aria-hidden="true">🖥</span>
          <span class="mi-text">
            <span class="mi-title">SSH Access</span>
            <span class="mi-sub">Pair workstations &amp; manage SSH keys</span>
          </span>
        </button>
        <button type="button" class="user-menu-item" role="menuitem" data-action="open-image-settings">
          <span class="mi-icon" aria-hidden="true">🎨</span>
          <span class="mi-text">
            <span class="mi-title">Image Generation</span>
            <span class="mi-sub">${imgGenOn ? esc(`Enabled · ${imgGenModel}`) : "Optional OpenAI-compatible key"}</span>
          </span>
        </button>
        <button type="button" class="user-menu-item" role="menuitem" data-action="open-notifications">
          <span class="mi-icon" aria-hidden="true">🔔</span>
          <span class="mi-text">
            <span class="mi-title">Notifications &amp; Android App</span>
            <span class="mi-sub">Push alerts, device pairing &amp; preferences</span>
          </span>
        </button>
        <button type="button" class="user-menu-item" role="menuitem" data-action="open-tts-pronunciations">
          <span class="mi-icon" aria-hidden="true">🗣</span>
          <span class="mi-text">
            <span class="mi-title">TTS Pronunciations</span>
            <span class="mi-sub">Global phonetic word &amp; domain guide</span>
          </span>
        </button>
        <button type="button" class="user-menu-item" role="menuitem" data-action="global-skills">
          <span class="mi-icon" aria-hidden="true">🧩</span>
          <span class="mi-text">
            <span class="mi-title">Skills</span>
            <span class="mi-sub">Global workspace skills</span>
          </span>
        </button>
        ${admin ? `
        <button type="button" class="user-menu-item ${errCount > 0 ? "logs-alert" : ""}" role="menuitem" data-action="open-logs">
          <span class="mi-icon" aria-hidden="true">📋</span>
          <span class="mi-text">
            <span class="mi-title">Logs</span>
            <span class="mi-sub">System &amp; error logs</span>
          </span>
          ${errCount > 0 ? `<span class="logs-count">${errCount}</span>` : ""}
        </button>` : ""}
        <button type="button" class="user-menu-item" role="menuitem" data-action="open-demos">
          <span class="mi-icon" aria-hidden="true">▶</span>
          <span class="mi-text">
            <span class="mi-title">Demos</span>
            <span class="mi-sub">Self-playing tours of what bots can do</span>
          </span>
        </button>
        ${fidoMode ? `
        <div class="user-menu-sep" role="separator"></div>
        <button type="button" class="user-menu-item" role="menuitem" data-action="sign-out">
          <span class="mi-icon" aria-hidden="true">↪</span>
          <span class="mi-text">
            <span class="mi-title">Sign Out</span>
            <span class="mi-sub">End this FIDO2 login session</span>
          </span>
        </button>` : ""}
        <div class="user-menu-sep" role="separator"></div>
        <div class="user-menu-zoom-row">
          <span class="user-menu-zoom-label">Text size</span>
          <span class="user-menu-zoom-controls">
            <button type="button" class="user-menu-zoom-btn" data-action="chat-zoom-dec" aria-label="Decrease chat text size">−</button>
            <button type="button" class="user-menu-zoom-btn" id="user-menu-zoom-val" data-action="chat-zoom-reset" title="Reset text size to 100%">${Math.round(chatTextScale * 100)}%</button>
            <button type="button" class="user-menu-zoom-btn" data-action="chat-zoom-inc" aria-label="Increase chat text size">+</button>
          </span>
        </div>
        <div class="user-menu-sep" role="separator"></div>
        <div class="user-menu-status" title="${escAttr(sseTitle)}">
          <div class="user-menu-status-head">
            <span class="conn-pill ${state.sse}"><span class="lamp"></span></span>
            <span>${sseLabel}</span>
          </div>
          <div class="user-menu-status-row"><span>Model</span><span class="mono">${esc((me && me.default_model) || "…")}</span></div>
          <div class="user-menu-status-row"><span>SearXNG</span><span>${me && me.searxng_enabled ? "Enabled" : "Disabled"}</span></div>
          <div class="user-menu-status-row"><span>Voice STT</span><span>${esc(me && me.stt_enabled ? (me.stt_model || "Enabled") : "Disabled")}</span></div>
          <div class="user-menu-status-row"><span>Phonon TTS</span><span>${esc(me && me.tts_enabled ? (me.tts_default_voice || "Enabled") : "Disabled")}</span></div>
          <div class="user-menu-status-row"><span>Image Gen</span><span>${esc(imgGenOn ? imgGenModel : "Disabled")}</span></div>
          <div class="user-menu-meta muted" data-audio-tab-status ${peekIsPrimaryAudioTab() ? "hidden" : ""}>Secondary tab (muted)</div>
        </div>
      </div>
    </div>
  `;
  updateTtsSpeakingPill();
}

const mobileBackStack = []; // LIFO of "pane" | "ws" | "drawer" | "user-menu" | "composer-menu" | "modal"
let ignoringBackPops = 0;
let pendingBackRestoreHash = "";
let pendingUnwindSteps = 0;
let pendingUnwindScheduled = false;

function isMobileDrawerViewport() {
  return window.innerWidth <= 640;
}

function flushPendingUnwind() {
  pendingUnwindScheduled = false;
  const count = pendingUnwindSteps;
  pendingUnwindSteps = 0;
  if (count <= 0) return;
  pendingBackRestoreHash = state.selectedBotId
    ? "#/bot/" + encodeURIComponent(state.selectedBotId)
    : location.hash;
  ignoringBackPops += 1;
  try {
    history.go(-count);
  } catch {
    ignoringBackPops = Math.max(0, ignoringBackPops - 1);
    if (ignoringBackPops === 0) pendingBackRestoreHash = "";
  }
}

function pushMobileBackLayer(kind) {
  if (kind !== "ws" && mobileBackStack.includes(kind)) return;
  // If an earlier layer was just closed in the same turn (e.g. closing the User
  // Menu popover and opening a Settings modal on the same tap), reuse its
  // history slot in-place instead of racing history.back() with pushState().
  if (pendingUnwindSteps > 0) {
    pendingUnwindSteps -= 1;
    mobileBackStack.push(kind);
    try {
      history.replaceState({ ratchetBack: kind }, "", location.href);
    } catch {
      /* ignore */
    }
    return;
  }
  try {
    history.pushState({ ratchetBack: kind }, "", location.href);
    mobileBackStack.push(kind);
  } catch {
    /* ignore sandboxed history restrictions */
  }
}

function unwindHistorySteps(count) {
  if (count <= 0) return;
  pendingUnwindSteps += count;
  if (!pendingUnwindScheduled) {
    pendingUnwindScheduled = true;
    queueMicrotask(flushPendingUnwind);
  }
}

function popMobileBackLayer(kind, fromPopstate = false) {
  const idx = mobileBackStack.lastIndexOf(kind);
  if (idx === -1) return;
  mobileBackStack.splice(idx, 1);
  if (fromPopstate) return;
  unwindHistorySteps(1);
}

function popMobileBackPredicate(pred, fromPopstate = false) {
  let removed = 0;
  for (let i = mobileBackStack.length - 1; i >= 0; i--) {
    if (pred(mobileBackStack[i])) {
      mobileBackStack.splice(i, 1);
      removed += 1;
    }
  }
  if (!fromPopstate && removed > 0) {
    unwindHistorySteps(removed);
  }
}

function popMobileWsLayers(maxCount = Infinity, fromPopstate = false) {
  let removed = 0;
  for (let i = mobileBackStack.length - 1; i >= 0 && removed < maxCount; i--) {
    if (mobileBackStack[i] === "ws") {
      mobileBackStack.splice(i, 1);
      removed += 1;
    }
  }
  if (!fromPopstate && removed > 0) {
    unwindHistorySteps(removed);
  }
}

function setMobileActivePane(pane, opts = {}) {
  const next = pane === "files" || pane === "terminal" || pane === "preview" ? pane : "chat";
  const prev = state.mobileActivePane;
  state.mobileActivePane = next;
  if (next === "chat") state.unreadShownFile = false;

  if (!opts.skipHistory && isNarrowWorkspace()) {
    if (next !== "chat" && prev === "chat") {
      pushMobileBackLayer("pane");
    } else if (next === "chat" && prev !== "chat") {
      popMobileBackPredicate((k) => k === "pane" || k === "ws", Boolean(opts.fromPopstate));
    } else if ((next === "terminal" || next === "preview") && prev === "files") {
      popMobileWsLayers(Infinity, Boolean(opts.fromPopstate));
    }
  }

  if (!opts.skipLayout) {
    applyWorkspaceLayout();
    syncWorkspacePane();
    renderHeader();
    if (selectedBot()) updateThreadHead(selectedBot());
  }
}

function sidebarCollapsed() {
  return localStorage.getItem("ratchet.sidebar") === "collapsed";
}
function setSidebarCollapsed(v, opts = {}) {
  const wasCollapsed = document.body.classList.contains("sidebar-collapsed");
  localStorage.setItem("ratchet.sidebar", v ? "collapsed" : "open");
  document.body.classList.toggle("sidebar-collapsed", v);

  // Sync a lightweight history sentinel when opening/closing the phone drawer
  // so Android's system Back gesture dismisses the drawer instead of exiting.
  if (!opts.skipHistory) {
    if (!v && wasCollapsed && isMobileDrawerViewport()) {
      pushMobileBackLayer("drawer");
    } else if (v) {
      popMobileBackLayer("drawer", Boolean(opts.fromPopstate));
    }
  }

  renderHeader();
  if (lastWorkspaceBreakpoint !== null) syncResponsiveWorkspaceMode();
  if (window.avatarTV) window.avatarTV.setVisible(!document.hidden);
  syncAvatarTVMeta();
  applyWorkspaceSplit();
  requestAnimationFrame(fitActiveTerminal);
}
function toggleSidebar() {
  setSidebarCollapsed(!sidebarCollapsed());
}

const POD_RUNNING_EMOJI = "\u{1F3C3}\u200D\u2642\uFE0F\u200D\u27A1\uFE0F";
const POD_IDLE_EMOJI = "\u{1F634}";
const POD_LOCKED_EMOJI = "\u{1F512}";
const POD_UNLOCKED_EMOJI = "\u{1F513}";

function isPodLocked(pod) {
  if (!pod || !pod.encrypted) return false;
  const vm = pod.vm_status || {};
  if (vm.state === "locked" || vm.locked === true) return true;
  if (vm.locked === false && (vm.state === "reaped" || vm.state === "active" || vm.state === "idle_grace" || vm.state === "booting")) {
    return false;
  }
  return Boolean(pod.locked);
}

// Fully scrub a locked encrypted Pod's chat state from client memory and
// localStorage so no plaintext messages, checkpoints, streams, drafts or
// open-thought/activity keys survive while the Pod is locked.
function purgeLockedPodClientState(podId) {
  const pod = state.pods.find((p) => p.id === podId);
  if (pod) pod.env = {};
  const bots = (pod && pod.bots) || [];
  const hadSelectedBot = bots.some(
    (b) => b.id === state.selectedBotId || (Array.isArray(b.tasks) && b.tasks.some((t) => t.id === state.selectedBotId))
  );
  let draftChanged = false;
  let thoughtsChanged = false;
  let groupsChanged = false;

  for (const bot of bots) {
    bot.env = {};
    const botId = bot.id;
    // Collect message seqs (for th-/act- keys) and interview ids (for
    // interviewDrafts) before we drop the thread.
    const thread = state.threads.get(botId);
    const seqs = new Set();
    const interviewIds = new Set();
    const secretIds = new Set();
    const alertIds = new Set();
    if (thread && Array.isArray(thread.messages)) {
      for (const m of thread.messages) {
        if (m && m.seq != null) seqs.add(String(m.seq));
        if (m && m.event_type === "interview_prompt") {
          const p = parseInterviewPrompt(m);
          if (p && p.id) interviewIds.add(p.id);
        }
        if (m && m.event_type === "secret_prompt") {
          const p = parseSecretPrompt(m);
          if (p && p.id) secretIds.add(p.id);
        }
        if (m && m.event_type === "user_alert") {
          const a = parseUserAlert(m);
          if (a && a.id) alertIds.add(a.id);
        }
        if (m && m.event_type === "alert_dismissed") {
          const aid = extractEventAttr(m.content, "alert_id");
          if (aid) alertIds.add(aid);
        }
      }
    }

    if (state.openThoughts.delete("th-stream-" + botId)) thoughtsChanged = true;
    for (const seq of seqs) {
      if (state.openThoughts.delete("th-" + seq)) thoughtsChanged = true;
      if (state.openGroups.delete("act-" + seq)) groupsChanged = true;
    }
    for (const iid of interviewIds) state.interviewDrafts.delete(iid);
    for (const sid of secretIds) {
      const d = state.secretDrafts.get(sid);
      if (d) d.value = "";
      state.secretDrafts.delete(sid);
    }
    for (const aid of alertIds) state.dismissingAlerts.delete(aid);
    for (const k of [...state.openToolFailures]) {
      if (k.startsWith("tf:" + botId + ":")) state.openToolFailures.delete(k);
    }

    // Drop the thread entirely: zero plaintext messages/checkpoints/pausedEvents.
    state.threads.delete(botId);
    // Wipe in-flight token/reasoning buffers.
    state.streams.delete(botId);
    // No stale "Thinking" badge while locked.
    const prevState = state.botStates.get(botId);
    state.botStates.set(botId, {
      state: "sleeping",
      current_activity: "",
      activity: "",
      seq: prevState ? prevState.seq || 0 : 0,
    });
    // Unsent composer draft + pending attachments.
    if (state.composerDrafts.delete(botId)) draftChanged = true;
    state.pendingAttachments.delete(botId);
    // Never show unread badges for a locked Pod.
    state.unreadCountByBot.delete(botId);
    // Drop any cached spoken-statement history for this now-locked Pod.
    state.speechHistory.delete(botId);
    state.lastInterruptedCaptionByBot.delete(botId);
    if (state.speechHistoryModalBotId === botId) closeModal();
  }

  // Purge any queued/in-flight spoken summaries for this (now locked) Pod.
  cancelPodSpeech(podId);
  for (const bot of bots) state.lastInterruptedCaptionByBot.delete(bot.id);
  persistUnreadCountByBot();
  syncUnreadDocumentTitle();

  // Close voice dictation recording into a bot of this Pod.
  if (voice.state !== "idle" && voice.target) {
    const sel = selectedBot();
    const recordingIntoPodBot =
      (voice.target.kind === "composer" && bots.some((b) => b.id === voice.target.botId)) ||
      (voice.target.kind !== "composer" && sel && bots.some((b) => b.id === sel.id));
    if (recordingIntoPodBot) finishVoice(false);
  }

  if (draftChanged) persistComposerDrafts();
  if (thoughtsChanged) persistOpenThoughts();
  if (groupsChanged) persistOpenGroups();

  // Wipe the bot roster from client memory so a locked Pod exposes zero bots.
  if (pod) pod.bots = [];
  const lockedWs = state.workspaceByPod.get(podId);
  if (lockedWs) {
    cancelWorkspaceAutoRefresh(lockedWs);
    closeWorkspaceFile(lockedWs);
    lockedWs.dirEntries.clear();
    lockedWs.dirErrors.clear();
    lockedWs.loadingDirs.clear();
    lockedWs.pendingTarget = null;
    lockedWs._revealPath = null;
    lockedWs.rootError = "";
    lockedWs.locked = true;
    lockedWs.hydratedTree = false;
    lockedWs.hydratingTree = false;
  }
  teardownPodPreviewForLock(podId);
  if (hadSelectedBot) {
    state.selectedBotId = null;
    state.selectedLockedPodId = podId;
    state.mountedBotId = null;
  }
  const filesHost = workspaceFilesHost();
  const curSelPod = selectedPod();
  if (curSelPod && curSelPod.id === podId) {
    syncWorkspacePane();
  } else if (filesHost && filesHost.dataset.podId === podId) {
    if (curSelPod) syncWorkspacePane();
    else if (pod) renderWorkspacePane(pod, getWsState(podId));
  }
}

function renderLockedThreadScreen(pod, bot) {
  return `
    <div class="thread-locked-screen">
      <div class="thread-locked-icon">${POD_LOCKED_EMOJI}</div>
      <div class="thread-locked-title">${esc(pod.display_name || pod.slug)} is locked</div>
      <div class="thread-locked-desc">
        Chat history, attachments, and <code>/workspace</code> files are encrypted at rest. Unlock this Pod with your FIDO2 hardware security key or offline recovery key to view messages and send prompts.
      </div>
      <div class="thread-locked-actions">
        <button type="button" class="btn primary" data-action="open-unlock-pod" data-pod-id="${escAttr(pod.id)}">${POD_UNLOCKED_EMOJI} Unlock Pod</button>
      </div>
    </div>`;
}

function ssePodLocked(ev) {
  if (!ev) return false;
  const pod = state.pods.find((p) => p.id === ev.pod_id) || (ev.bot_id ? findPodForBot(ev.bot_id) : null);
  return Boolean(pod && isPodLocked(pod));
}

function fmtRelativeUntil(iso) {
  if (!iso) return "when FIDO auth expires or on restart";
  const ms = new Date(iso).getTime() - Date.now();
  if (!Number.isFinite(ms) || ms <= 0) return "soon";
  const mins = Math.round(ms / 60000);
  if (mins < 60) return `in ${Math.max(1, mins)}m`;
  const hrs = (mins / 60).toFixed(mins % 60 === 0 ? 0 : 1);
  return `in ${hrs}h`;
}

function podAutoLockWindowMs(pod) {
  if (!pod || !pod.encrypted) return 0;
  const sec = Number(
    (pod.vm_status && pod.vm_status.auto_lock_seconds) ||
      pod.auto_lock_seconds ||
      (state.me && state.me.default_auto_lock_seconds) ||
      43200
  );
  return sec > 0 ? sec * 1000 : 43200 * 1000;
}

// Returns warning metadata when an unlocked encrypted Pod has strictly <20% of
// its active FIDO auth unlock window remaining; null otherwise.
function getPodAutoLockExpiringInfo(pod, nowMs = Date.now()) {
  if (!pod || !pod.encrypted || isPodLocked(pod)) return null;
  const untilIso = pod.vm_status && pod.vm_status.unlocked_until;
  if (!untilIso) return null;
  const untilMs = new Date(untilIso).getTime();
  if (!Number.isFinite(untilMs)) return null;
  const totalMs = podAutoLockWindowMs(pod);
  if (!(totalMs > 0)) return null;
  const remMs = untilMs - nowMs;
  if (!(remMs > 0 && remMs < totalMs * 0.2)) return null;
  const ratio = remMs / totalMs;
  const pctLeft = Math.max(1, Math.min(19, Math.floor(ratio * 100)));
  const pctLabel = ratio < 0.01 ? "<1%" : `${pctLeft}%`;
  const critical = remMs <= Math.min(2 * 60 * 1000, totalMs * 0.05);
  return { pod, untilIso, untilMs, remMs, totalMs, pctLeft, pctLabel, critical };
}

function computeExpiringUnlockedPods(nowMs = Date.now()) {
  const list = [];
  for (const pod of state.pods || []) {
    const info = getPodAutoLockExpiringInfo(pod, nowMs);
    if (info) list.push(info);
  }
  list.sort((a, b) => a.remMs - b.remMs);
  return list;
}

function renderAutoLockWarningBanner(info) {
  const { pod, untilIso, pctLabel, critical } = info;
  const sev = critical ? "critical" : "warning";
  const podTitle = pod.display_name || pod.slug || "Pod";
  return `
    <div class="alert-banner ${sev} pod-autolock-warn-banner" data-autolock-warn-pod="${escAttr(pod.id)}" role="alert">
      <span class="alert-severity-icon" aria-hidden="true">${critical ? "🚨" : "⏳"}</span>
      <span class="alert-cat-pill ${sev}">FIDO Auto-Lock</span>
      <div class="alert-banner-main">
        <div class="alert-banner-head">
          <strong class="alert-banner-title">Encrypted Pod &ldquo;${esc(podTitle)}&rdquo; auto-locks in <span data-autolock-countdown-pod="${escAttr(pod.id)}">${esc(fmtCountdown(untilIso))}</span> (<span data-autolock-pct-pod="${escAttr(pod.id)}">${esc(pctLabel)}</span> time left)</strong>
        </div>
        <div class="alert-banner-msg">Less than 20% of its FIDO auth unlock window remains. Extend the timeout with your security key lest it auto-lock.</div>
      </div>
      <div class="alert-banner-actions">
        <button type="button" class="btn small primary pod-autolock-extend-btn" data-action="pod-extend-unlock" data-pod-id="${escAttr(pod.id)}" data-extend-pod-btn="${escAttr(pod.id)}" title="Touch the FIDO2 security key that unlocked this Pod to extend its FIDO auth timeout (Shift+click for +24h)">🔑 Extend Timeout</button>
        <button type="button" class="btn small ghost" data-action="pod-extend-unlock-24h" data-pod-id="${escAttr(pod.id)}" data-extend-pod-btn="${escAttr(pod.id)}" title="Authenticate with your FIDO2 security key to extend for 24 hours">+24h</button>
      </div>
    </div>`;
}

function vmPill(vm, pod) {
  const podId = pod.id;
  const s = (vm && vm.state) || "reaped";
  const encrypted = Boolean((vm && vm.encrypted) || (pod && pod.encrypted));
  const locked = isPodLocked(pod);

  if (locked || s === "locked") {
    const tip = "Encrypted workspace is locked — click to unlock with your hardware security key or offline recovery key";
    return `<button type="button" class="icon-btn pod-activity-emoji locked" data-action="open-unlock-pod" data-pod-id="${escAttr(podId)}" title="${escAttr(tip)}" aria-label="Encrypted Pod locked — click to unlock">${POD_LOCKED_EMOJI}</button>`;
  }
  if (s === "reaped") return "";
  const cpu = vm ? vm.cpu_percent : null;
  const cpuLim = Number(vm && vm.cpu_limit) || 0;
  const cname = (vm && vm.container_name) || "—";
  const cpuCap = cpuLim > 0 ? ` (limit ${cpuLim} CPU${cpuLim === 1 ? "" : "s"})` : "";
  const memLimBytes = Number(vm && vm.memory_limit_bytes) || (vm && vm.memory_limit_mb ? Number(vm.memory_limit_mb) * 1024 * 1024 : 0);
  const memStr = memLimBytes > 0 ? `${fmtBytes(vm && vm.memory_bytes)} / ${fmtBytes(memLimBytes)}` : `${fmtBytes(vm && vm.memory_bytes)}`;
  const encLine = encrypted ? `\nEncryption: gocryptfs unlocked (auto-locks ${fmtRelativeUntil(vm && vm.unlocked_until)})` : "";
  const tip = `Container: ${cname}\nState: ${s}${encLine}\nCPU: ${fmtCPU(cpu)}${cpuCap}\nMemory: ${memStr}\nActive turns: ${(vm && vm.active_turns) ?? 0}\nUser procs: ${(vm && vm.user_procs) ?? 0}\nClick for live top view`;
  const emoji = s === "idle_grace" ? POD_IDLE_EMOJI : POD_RUNNING_EMOJI;
  const tmuxIcon = vm && vm.tmux_active
    ? `<button type="button" class="icon-btn pod-activity-emoji pod-tmux-icon" data-action="open-pod-terminal" data-pod-id="${escAttr(podId)}" title="Active Pod tmux session (keeping container alive) — click to open terminal" aria-label="Open Pod tmux terminal">&gt;_</button>`
    : "";
  return `<span class="pod-activity-group"><button type="button" class="icon-btn pod-activity-emoji" data-action="open-pod-top" data-pod-id="${escAttr(podId)}" title="${escAttr(tip)}" aria-label="${escAttr(`Pod ${s} — open live top`)}">${emoji}</button>${tmuxIcon}</span>`;
}

const SPEAKER_ON_SVG = `<svg width="13" height="13" viewBox="0 0 16 16" fill="none" aria-hidden="true"><path d="M2.5 6.2H5.1L8.6 3.2V12.8L5.1 9.8H2.5V6.2Z" stroke="currentColor" stroke-width="1.5" stroke-linejoin="round"/><path d="M11 5.5C11.9 6.3 12.4 7.1 12.4 8C12.4 8.9 11.9 9.7 11 10.5M12.8 3.7C14.3 4.9 15 6.4 15 8C15 9.6 14.3 11.1 12.8 12.3" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/></svg>`;
const SPEAKER_OFF_SVG = `<svg width="13" height="13" viewBox="0 0 16 16" fill="none" aria-hidden="true"><path d="M2.5 6.2H5.1L8.6 3.2V12.8L5.1 9.8H2.5V6.2Z" stroke="currentColor" stroke-width="1.5" stroke-linejoin="round"/><path d="M11.2 6L14.6 9.4M14.6 6L11.2 9.4" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/></svg>`;

function activityLabel(s) {
  return (
    {
      thinking: "Thinking",
      running_tool: "Running tool",
      paused_hops: "Paused (hop limit)",
      compacting: "Compacting",
      waiting_input: "Awaiting answer",
    }[s] || ""
  );
}

function renderBotRow(bot) {
  const st = botStateOf(bot);
  const s = st.state || "sleeping";
  const activity = s === "sleeping" ? "" : st.current_activity || activityLabel(s);
  const selected = state.selectedBotId === bot.id;
  const pod = findPodForBot(bot.id);
  const locked = pod && isPodLocked(pod);
  const unread = locked ? 0 : state.unreadCountByBot.get(bot.id) || 0;
  const unreadBadge =
    unread > 0
      ? `<span class="bot-unread-badge" title="${unread} unread ${unread === 1 ? "message" : "messages"}" aria-label="${unread} unread ${unread === 1 ? "message" : "messages"}">${unread > 99 ? "99+" : unread}</span>`
      : "";
  let alertBadge = "";
  if (!locked) {
    const activeAlertCount = computeActiveAlerts(getThread(bot.id)).activeList.length;
    if (activeAlertCount > 0) {
      alertBadge = `<span class="bot-alert-badge" title="${activeAlertCount} undismissed alert${activeAlertCount === 1 ? "" : "s"}">🚨 ${activeAlertCount}</span>`;
    }
  }
  const ttsServerOn = ttsServerEnabled();
  const botTtsOn = Boolean(bot.tts_enabled) && ttsServerOn;
  const ttsTitle = !ttsServerOn
    ? "Phonon TTS is not enabled on the server"
    : bot.tts_enabled
      ? `Spoken summaries on (${bot.tts_voice || ttsDefaultVoice()}) — click to mute`
      : `Spoken summaries muted — click to enable (${bot.tts_voice || ttsDefaultVoice()})`;
  const ttsBtn = !locked
    ? `<button type="button" class="icon-btn bot-tts-btn ${botTtsOn ? "is-on" : "is-off"}" data-action="bot-tts-toggle" data-bot-id="${escAttr(bot.id)}" aria-pressed="${botTtsOn ? "true" : "false"}" title="${escAttr(ttsTitle)}" aria-label="${escAttr(botTtsOn ? "Disable spoken summaries" : "Enable spoken summaries")}" ${!ttsServerOn ? "disabled" : ""}>${botTtsOn ? SPEAKER_ON_SVG : SPEAKER_OFF_SVG}</button>`
    : "";
  const headId = normalizeAvatarHead(bot.avatar_head);
  return `
    <div class="bot-row ${selected ? "selected" : ""} ${unread > 0 ? "has-unread" : ""}" data-action="select-bot" data-bot-id="${escAttr(bot.id)}" draggable="true" data-bot-drag-id="${escAttr(bot.id)}" data-bot-pod-id="${escAttr(bot.pod_id)}">
      <span class="bot-avatar-badge ${s}" ${activity ? `title="${escAttr(activity)}"` : ""}>
        <canvas class="bot-row-avatar ${headId === "cyber" ? "is-pixelated" : ""}" width="${headId === "cyber" ? 80 : 96}" height="${headId === "cyber" ? 80 : 96}" data-bot-id="${escAttr(bot.id)}" data-head-id="${escAttr(headId)}" data-avatar-config="${escAttr(bot.avatar_config || "")}"></canvas>
        <span class="status-dot ${s}"></span>
      </span>
      <span class="bot-name">${esc(bot.display_name || bot.name)}</span>
      ${unreadBadge}
      ${alertBadge}
      <span class="bot-row-spacer"></span>
      ${activity ? `<span class="bot-activity">${esc(activity)}</span>` : ""}
      ${ttsBtn}
      <button type="button" class="icon-btn bot-row-ellipsis" data-action="bot-menu" data-bot-id="${escAttr(bot.id)}" title="Bot menu" aria-label="Bot menu" aria-haspopup="menu" aria-expanded="false">⋯</button>
    </div>`;
}

function renderTaskRow(task) {
  const st = botStateOf(task);
  const s = st.state || "sleeping";
  const selected = state.selectedBotId === task.id;
  const pod = findPodForBot(task.id);
  const locked = Boolean(pod && isPodLocked(pod));
  const closed = task.task_status === "closed";
  const unread = locked ? 0 : state.unreadCountByBot.get(task.id) || 0;
  const unreadBadge =
    unread > 0
      ? `<span class="bot-unread-badge" title="${unread} unread ${unread === 1 ? "message" : "messages"}">${unread > 99 ? "99+" : unread}</span>`
      : "";
  const thinking = s === "thinking" || s === "running_tool" || s === "compacting";
  const activity = s === "sleeping" ? "" : st.current_activity || activityLabel(s);
  return `
    <div class="task-row ${selected ? "selected" : ""} ${closed ? "closed" : ""} ${unread > 0 ? "has-unread" : ""}" data-action="select-bot" data-bot-id="${escAttr(task.id)}">
      <span class="task-status-dot ${s}" ${activity ? `title="${escAttr(activity)}"` : ""}></span>
      <span class="task-title">${esc(taskTitle(task))}</span>
      ${closed ? taskStatusPillHTML(task) : thinking ? `<span class="task-thinking" aria-hidden="true">…</span>` : ""}
      ${unreadBadge}
      <span class="bot-row-spacer"></span>
      <button type="button" class="icon-btn task-row-ellipsis" data-action="task-menu" data-task-id="${escAttr(task.id)}" title="Task menu" aria-label="Task menu" aria-haspopup="menu" aria-expanded="false">⋯</button>
    </div>`;
}

function closedTasksKey(botId) {
  return "ratchet.closedTasks." + botId;
}

function renderClosedTasksToggle(bot) {
  const closed = closedTasksOf(bot);
  if (!closed.length) return "";
  const isOpen = storageGet(closedTasksKey(bot.id)) === "1";
  return `
    <button type="button" class="closed-tasks-toggle ${isOpen ? "open" : ""}" data-action="toggle-closed-tasks" data-bot-id="${escAttr(bot.id)}" aria-expanded="${isOpen ? "true" : "false"}">
      <span class="closed-tasks-caret" aria-hidden="true">${isOpen ? "▾" : "▸"}</span>
      <span>${closed.length} closed task${closed.length === 1 ? "" : "s"}</span>
    </button>
    ${isOpen ? `<div class="closed-tasks-list">${closed.map(renderTaskRow).join("")}</div>` : ""}`;
}

function renderBotWithTasks(bot) {
  const open = openTasksOf(bot);
  const closed = closedTasksOf(bot);
  if (!open.length && !closed.length) return renderBotRow(bot);
  return renderBotRow(bot) + open.map(renderTaskRow).join("") + renderClosedTasksToggle(bot);
}

function renderPodSection(pod) {
  const locked = isPodLocked(pod);
  const open = !locked && !state.closedPods.has(pod.id);
  const vm = pod.vm_status || {};
  const priv = pod.privileged ? `<span class="pill privileged">Privileged</span>` : "";
  const restart = pod.privileged_restart_required ? `<span class="pill restart">Restart required</span>` : "";
  const bots = locked ? "" : activePodBots(pod).map(renderBotWithTasks).join("");
  const isSelectedLocked = locked && !selectedBot() && state.selectedLockedPodId === pod.id;
  let podUnread = 0;
  if (!locked) {
    for (const b of podThreads(pod)) podUnread += state.unreadCountByBot.get(b.id) || 0;
  }
  const podUnreadBadge =
    !open && podUnread > 0
      ? `<span class="bot-unread-badge pod-unread-badge" title="${podUnread} unread in collapsed Pod">${podUnread > 99 ? "99+" : podUnread}</span>`
      : "";
  const podTitle = pod.display_name || pod.slug;
  const podHover = pod.display_name && pod.slug && pod.display_name !== pod.slug ? `${pod.display_name} (${pod.slug})` : podTitle;
  const expInfo = getPodAutoLockExpiringInfo(pod);
  const autoLockWarnPill = expInfo
    ? `<button type="button" class="pill autolock-warn ${expInfo.critical ? "critical" : ""}" data-action="pod-extend-unlock" data-pod-id="${escAttr(pod.id)}" data-extend-pod-btn="${escAttr(pod.id)}" title="${escAttr(`Warning: ${expInfo.pctLabel} of FIDO auth time left (auto-locks in ${fmtCountdown(expInfo.untilIso)}) — click to extend timeout with security key`)}" aria-label="${escAttr(`Extend FIDO auth timeout for ${podTitle}`)}">⏳ <span data-autolock-countdown-pod="${escAttr(pod.id)}">${esc(fmtCountdown(expInfo.untilIso))}</span></button>`
    : "";
  return `
    <div class="pod-section">
      <div class="pod-row ${open ? "open" : ""} ${locked ? "locked" : ""} ${isSelectedLocked ? "selected-locked" : ""}" data-action="toggle-pod" data-pod-id="${escAttr(pod.id)}" draggable="true" data-pod-drag-id="${escAttr(pod.id)}">
        <span class="pod-caret">▶</span>
        <span class="pod-name" title="${escAttr(podHover)}">${esc(podTitle)}</span>
        <span class="pod-pills">${vmPill(vm, pod)}${autoLockWarnPill}${priv}${restart}${podUnreadBadge}
          ${locked ? "" : `<button type="button" class="icon-btn pod-add-bot" data-action="new-bot" data-pod-id="${escAttr(pod.id)}" title="New bot" aria-label="New bot">+</button>`}
          <button type="button" class="icon-btn" data-action="pod-settings" data-pod-id="${escAttr(pod.id)}" title="Pod settings" aria-label="Pod settings">⚙</button>
        </span>
      </div>
      ${open && !locked ? `<div class="bot-list">${bots}</div>` : ""}
    </div>`;
}

function renderSidebar() {
  const pods = state.pods;
  $("#sidebar-pods-slot").innerHTML = `
    <div class="sidebar-head">
      <span class="title">Pods</span>
      <button class="btn ghost small" data-action="new-pod">+ New Pod</button>
    </div>
    ${pods.map(renderPodSection).join("") || `<div class="muted small" style="padding:10px 14px">No Pods yet — create one to begin.</div>`}
  `;
  syncAvatarTVMeta();
  if (window.avatarTV && window.avatarTV.paintThumbnails) window.avatarTV.paintThumbnails();
}

// Real bots only. Drag-reorder, pod-bot management and bot-pickers must use
// this (NOT allThreads) so tasks are never treated as top-level bots.
function allBots() {
  return state.pods.flatMap((p) => activePodBots(p));
}
// Every thread (real bots + nested open/closed tasks) in a stable sidebar order,
// used by unified lookups, channel numbering and unread aggregation.
function allThreads() {
  const out = [];
  for (const p of state.pods) {
    for (const b of activePodBots(p)) {
      out.push(b);
      const tasks = nestedTasks(b).slice().sort((a, b) => (a.task_seq || 0) - (b.task_seq || 0));
      for (const t of tasks) out.push(t);
    }
  }
  return out;
}

// ---------------------------------------------------------------------------
// 3c. Portal-rendered context menu (never clipped by sidebar overflow)
// ---------------------------------------------------------------------------

let contextMenu = null; // { el, trigger, returnFocus }

function contextMenuKeydown(e) {
  const menu = contextMenu && contextMenu.el;
  if (!menu) return;
  const items = [...menu.querySelectorAll(".context-menu-item:not(:disabled)")];
  if (!items.length) return;
  const idx = items.indexOf(document.activeElement);
  if (e.key === "Escape") {
    e.preventDefault();
    closeContextMenu();
  } else if (e.key === "ArrowDown") {
    e.preventDefault();
    items[(idx + 1) % items.length].focus({ preventScroll: true });
  } else if (e.key === "ArrowUp") {
    e.preventDefault();
    items[(idx - 1 + items.length) % items.length].focus({ preventScroll: true });
  } else if (e.key === "Tab") {
    closeContextMenu();
  }
}

function contextMenuScroll() {
  closeContextMenu();
}

function closeContextMenu() {
  if (!contextMenu) return;
  const { el, trigger, returnFocus } = contextMenu;
  contextMenu = null;
  el.remove();
  document.removeEventListener("keydown", contextMenuKeydown);
  document.removeEventListener("scroll", contextMenuScroll, true);
  window.removeEventListener("resize", contextMenuScroll);
  trigger.classList.remove("is-open");
  trigger.setAttribute("aria-expanded", "false");
  if (returnFocus && typeof returnFocus.focus === "function") {
    try {
      returnFocus.focus({ preventScroll: true });
    } catch {
      /* ignore */
    }
  }
}

function openContextMenu(trigger, itemsHTML) {
  if (contextMenu && contextMenu.trigger === trigger) {
    closeContextMenu();
    return;
  }
  closeContextMenu();
  const menu = document.createElement("div");
  menu.className = "context-menu";
  menu.setAttribute("role", "menu");
  menu.innerHTML = itemsHTML;
  document.body.appendChild(menu);
  contextMenu = { el: menu, trigger, returnFocus: document.activeElement };
  // Position via getBoundingClientRect with viewport edge clamping. `visibility`
  // is briefly hidden so offsetWidth/Height are measured before paint.
  const r = trigger.getBoundingClientRect();
  menu.style.visibility = "hidden";
  const mw = menu.offsetWidth;
  const mh = menu.offsetHeight;
  const pad = 8;
  const vw = window.innerWidth || document.documentElement.clientWidth;
  const vh = window.innerHeight || document.documentElement.clientHeight;
  let left = r.left;
  let top = r.bottom + 4;
  if (left + mw > vw - pad) left = Math.max(pad, vw - mw - pad);
  if (top + mh > vh - pad) top = Math.max(pad, r.top - mh - 4);
  if (top + mh > vh - pad) top = Math.max(pad, vh - mh - pad);
  menu.style.left = Math.round(Math.max(pad, left)) + "px";
  menu.style.top = Math.round(Math.max(pad, top)) + "px";
  menu.style.visibility = "";
  trigger.classList.add("is-open");
  trigger.setAttribute("aria-expanded", "true");
  menu.addEventListener("click", () => {
    // Run the delegated data-action first (same click bubble), then close.
    setTimeout(closeContextMenu, 0);
  });
  document.addEventListener("keydown", contextMenuKeydown);
  document.addEventListener("scroll", contextMenuScroll, true);
  window.addEventListener("resize", contextMenuScroll);
  const first = menu.querySelector(".context-menu-item:not(:disabled)");
  if (first) first.focus({ preventScroll: true });
}

function contextMenuItemHTML(label, action, attrs = {}) {
  const icon = attrs.icon ? `<span class="mi-icon" aria-hidden="true">${attrs.icon}</span>` : "";
  const extra = attrs.extra || "";
  return `<button type="button" class="context-menu-item ${attrs.danger ? "danger" : ""}" role="menuitem" data-action="${escAttr(action)}" ${extra} ${attrs.disabled ? "disabled" : ""}>${icon}<span>${esc(label)}</span></button>`;
}

// ---------------------------------------------------------------------------
// 3d. Task actions (create / close / reopen / rename / delete)
// ---------------------------------------------------------------------------

async function createTaskForBot(botId, { title, description, prompt }) {
  const task = await api(`/api/bots/${encodeURIComponent(botId)}/tasks`, {
    method: "POST",
    body: { title, description, prompt },
  });
  return task;
}

async function closeTaskById(taskId, opts = {}) {
  return await api(`/api/bots/${encodeURIComponent(taskId)}/close`, { method: "POST", body: opts });
}

async function reopenTaskById(taskId) {
  return await api(`/api/bots/${encodeURIComponent(taskId)}/reopen`, { method: "POST" });
}

async function renameTaskById(taskId, title) {
  return await api(`/api/bots/${encodeURIComponent(taskId)}`, {
    method: "PUT",
    body: { task_title: title },
  });
}

async function deleteTaskById(taskId) {
  await api(`/api/bots/${encodeURIComponent(taskId)}`, { method: "DELETE" });
}

function openNewTaskModal(bot) {
  if (!bot || isTaskBot(bot)) return;
  openModal(`New Task · ${esc(botLabel(bot))}`, `
    <form data-form="task-create" data-bot-id="${escAttr(bot.id)}">
      ${field("Title (optional)", `<input type="text" name="title" placeholder="e.g. Investigate CI flake" autocomplete="off">`)}
      ${field("Description / initial prompt", `<textarea name="description" rows="3" placeholder="What should this task do?" style="resize:vertical; min-height:64px"></textarea>`, "The task starts with this as its first work prompt.")}
      <div class="modal-foot"><button type="submit" class="btn primary">Create Task</button></div>
    </form>`, {
    onMount: (root) => {
      const inp = root.querySelector('input[name="title"]');
      if (inp) setTimeout(() => inp.focus(), 0);
    },
  });
}

function openRenameTaskModal(task) {
  if (!task || !isTaskBot(task)) return;
  openModal("Rename Task", `
    <form data-form="task-rename" data-task-id="${escAttr(task.id)}">
      ${field("Title", `<input type="text" name="title" value="${escAttr(task.task_title || "")}" autocomplete="off">`)}
      <div class="modal-foot"><button type="submit" class="btn primary">Save</button></div>
    </form>`, {
    onMount: (root) => {
      const inp = root.querySelector('input[name="title"]');
      if (inp) {
        setTimeout(() => inp.focus(), 0);
        inp.select();
      }
    },
  });
}

async function saveNewTask(form) {
  const botId = form.dataset.botId;
  const fd = new FormData(form);
  const title = String(fd.get("title") || "").trim();
  const description = String(fd.get("description") || "").trim();
  const prompt = description;
  if (!description) {
    toast("Enter a description or initial prompt", "warn");
    return;
  }
  const btn = form.querySelector('button[type="submit"]');
  if (btn) btn.disabled = true;
  try {
    const task = await createTaskForBot(botId, { title, description, prompt });
    toast("Task created", "ok");
    closeModal();
    if (task && task.id) selectBot(task.id);
  } catch (e) {
    toast(e.message, "error");
    if (btn) btn.disabled = false;
  }
}

async function saveRenameTask(form) {
  const taskId = form.dataset.taskId;
  const title = String(new FormData(form).get("title") || "").trim();
  if (!title) {
    toast("Title cannot be empty", "warn");
    return;
  }
  const btn = form.querySelector('button[type="submit"]');
  if (btn) btn.disabled = true;
  try {
    await renameTaskById(taskId, title);
    toast("Task renamed", "ok");
    closeModal();
  } catch (e) {
    toast(e.message, "error");
    if (btn) btn.disabled = false;
  }
}

function taskCloseAction(taskId) {
  const task = findBot(taskId);
  if (task && isTaskBot(task)) openCloseTaskModal(task);
}

function openCloseTaskModal(task) {
  if (!task || !isTaskBot(task)) return;
  const parent = findParentBot(task.id);
  const parentName = parent ? botLabel(parent) : (task.parent_bot_id || "parent");
  openModal("Close Task", `
    <form data-form="task-close" data-task-id="${escAttr(task.id)}">
      ${field("Notify parent", `<label class="check-row"><input type="checkbox" name="notify_parent" value="1" /><span>Notify parent bot (${esc(parentName)})</span></label>`, "Leave unchecked to close quietly without waking the parent.")}
      <div class="task-close-notify-fields" hidden>
        ${field("Note / summary for parent", `<input type="text" name="summary" placeholder="e.g. Shipped the requested change" autocomplete="off">`)}
        ${field("Deliverable / output", `<textarea name="output" rows="4" placeholder="Leave blank to automatically include the task's latest reply" style="resize:vertical; min-height:64px"></textarea>`)}
      </div>
      <div class="modal-foot"><button type="submit" class="btn primary">Close Task</button></div>
    </form>`, {
    onMount: (root) => {
      const cb = root.querySelector('input[name="notify_parent"]');
      const fields = root.querySelector(".task-close-notify-fields");
      const btn = root.querySelector('button[type="submit"]');
      const sync = () => {
        const on = cb && cb.checked;
        if (fields) fields.hidden = !on;
        if (btn) btn.textContent = on ? "Close & Notify Parent" : "Close Task";
      };
      if (cb) cb.addEventListener("change", sync);
      sync();
    },
  });
}

async function saveCloseTask(form) {
  const taskId = form.dataset.taskId;
  const notifyParent = Boolean(form.querySelector('input[name="notify_parent"]')?.checked);
  const summary = String(new FormData(form).get("summary") || "").trim();
  const output = String(new FormData(form).get("output") || "").trim();
  const btn = form.querySelector('button[type="submit"]');
  if (btn) btn.disabled = true;
  try {
    await closeTaskById(taskId, { notify_parent: notifyParent, summary, output });
    toast(notifyParent ? "Task closed & parent notified" : "Task closed", "ok");
    closeModal();
  } catch (e) {
    toast(e.message, "error");
    if (btn) btn.disabled = false;
  }
}

async function taskReopenAction(taskId) {
  try {
    await reopenTaskById(taskId);
    toast("Task reopened", "ok");
  } catch (e) {
    toast(e.message, "error");
  }
}

async function taskDeleteAction(taskId) {
  const task = findBot(taskId);
  const label = isTaskBot(task) ? taskTitle(task) : "this task";
  if (!confirm(`Permanently delete closed task "${label}" and its chat history? This cannot be undone.`)) return;
  try {
    await deleteTaskById(taskId);
    toast("Task deleted", "ok");
  } catch (e) {
    toast(e.message, "error");
  }
}

function openBotMenu(trigger) {
  const bot = findBot(trigger.dataset.botId);
  if (!bot) return;
  const items = [
    contextMenuItemHTML("New Task", "new-task", { icon: "＋", extra: `data-bot-id="${escAttr(bot.id)}"`, disabled: Boolean(bot.archived) }),
    contextMenuItemHTML("Settings", "bot-settings", { icon: "⚙", extra: `data-bot-id="${escAttr(bot.id)}"` }),
    bot.archived
      ? contextMenuItemHTML("Unarchive", "bot-menu-unarchive", { icon: "↩", extra: `data-bot-id="${escAttr(bot.id)}"` })
      : contextMenuItemHTML("Archive", "bot-menu-archive", { icon: "🗄", extra: `data-bot-id="${escAttr(bot.id)}"` }),
  ].join("");
  openContextMenu(trigger, items);
}

function openTaskMenu(trigger) {
  const task = findBot(trigger.dataset.taskId);
  if (!task || !isTaskBot(task)) return;
  const parent = findParentBot(task.id);
  const isClosed = task.task_status === "closed";
  const items = [
    contextMenuItemHTML("Rename", "task-rename", { icon: "✎", extra: `data-task-id="${escAttr(task.id)}"` }),
    isClosed
      ? contextMenuItemHTML("Reopen", "task-reopen", { icon: "↻", extra: `data-task-id="${escAttr(task.id)}"` })
      : contextMenuItemHTML("Close", "task-close", { icon: "✓", extra: `data-task-id="${escAttr(task.id)}"` }),
    contextMenuItemHTML("Parent Settings", "parent-settings", { icon: "⚙", extra: `data-bot-id="${escAttr(parent ? parent.id : "")}"`, disabled: !parent }),
    isClosed ? contextMenuItemHTML("Delete", "task-delete", { icon: "🗑", danger: true, extra: `data-task-id="${escAttr(task.id)}"` }) : "",
  ].join("");
  openContextMenu(trigger, items);
}

// This browser has tried a bot's own avatar shader: tell the server how it
// went (it runs, or the compile error, or that it was too slow), so that the
// bot that wrote it can read the result and fix it. Only an editor of the
// bot's pod may file a report; anyone else's is refused, which is fine.
function reportAvatarShader(result) {
  if (!result || !result.shaderId) return;
  const needle = JSON.stringify(result.shaderId);
  for (const bot of allBots()) {
    const raw = bot.avatar_config || "";
    if (!raw.includes(needle)) continue;
    let cfg = null;
    try {
      cfg = JSON.parse(raw);
    } catch {
      cfg = null;
    }
    if (!cfg || cfg.shaderId !== result.shaderId) continue;
    const was = cfg.shaderStatus;
    if (was && was.id === result.shaderId && Boolean(was.ok) === result.ok && (result.ok ? was.resolution === result.resolution : was.stage === result.stage)) continue;
    fetch(`/api/bots/${encodeURIComponent(bot.id)}/avatar/shader-report`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ shader_id: result.shaderId, ok: result.ok, stage: result.stage, message: result.message, resolution: result.resolution, frame_ms: result.frameMs }),
    }).catch(() => {});
  }
}

// Clear any selection, unread, speech, or stream state for a bot that was
// archived or permanently deleted. Picks a sane active-bot replacement when the
// affected bot was the one being viewed.
function deselectArchivedOrRemovedBot(botId, preferredPodId, replacementId) {
  cancelBotSpeech(botId);
  state.streams.delete(botId);
  state.unreadCountByBot.delete(botId);
  persistUnreadCountByBot();
  syncUnreadDocumentTitle();
  if (state.selectedBotId !== botId) return;
  const preferredPod = preferredPodId ? state.pods.find((p) => p.id === preferredPodId) : null;
  // A deleted task switches cleanly to its parent; everything else picks the
  // first real bot in the preferred pod (or anywhere).
  let pick = replacementId ? findBot(replacementId) : null;
  if (!pick || (isTaskBot(pick) && (!findParentBot(pick.id) || findParentBot(pick.id).archived))) {
    pick = (preferredPod && activePodBots(preferredPod)[0]) || allBots()[0] || null;
  }
  state.selectedBotId = pick ? pick.id : null;
  state.mountedBotId = null;
  persistSelectedBot();
  renderSidebar();
  renderHeader();
  renderMain();
  if (pick && !getThread(pick.id).loaded) loadThread(pick.id, { scroll: "bottom" });
}

// When a real bot is archived, a child task of it can no longer be shown (the
// task follows parent archive). If one is currently selected, switch away
// cleanly so an orphaned task thread is never left mounted.
function deselectChildTaskIfParentArchived(parentBotId, podId) {
  if (!state.selectedBotId || !parentBotId) return;
  const sel = findBot(state.selectedBotId);
  if (!sel || !isTaskBot(sel) || sel.parent_bot_id !== parentBotId) return;
  deselectArchivedOrRemovedBot(sel.id, podId);
}

let avatarTvPopped = false;
let avatarTvPopHoldTimer = null;

function clearAvatarTvPopTimer() {
  if (avatarTvPopHoldTimer) {
    clearTimeout(avatarTvPopHoldTimer);
    avatarTvPopHoldTimer = null;
  }
}

// Refresh the TV lower-third text/attributes only — never recreate the canvas.
function syncAvatarTVMeta() {
  const tv = window.avatarTV;
  if (!tv) return;
  const all = allThreads();
  const sel = selectedBot();
  const selPod = sel ? findPodForBot(sel.id) : null;
  const lockedSel = Boolean(selPod && isPodLocked(selPod));
  const sp = ttsPlayer.speaking && ttsPlayer.current;
  const collapsed = sidebarCollapsed();
  let label = "STANDBY";
  let channelNum = 1;
  let headId = "ratchet";
  let avatarConfig = "";
  let botId = "";
  let podId = "";
  let isPreview = false;
  if (sp) {
    isPreview = sp.kind === "preview";
    if (isPreview) {
      label = `Preview · ${sp.voice || "default"}`;
      headId = normalizeAvatarHead(sp.headId || state.previewAvatarHead || "ratchet");
      avatarConfig = sp.avatarConfig || state.previewAvatarConfig || "";
    } else {
      const bot = findBot(sp.botId);
      if (bot) {
        const ch = resolveBotChannel(bot, all);
        channelNum = ch.channelNum;
        headId = normalizeAvatarHead((bot && bot.avatar_head) || sp.headId);
        avatarConfig = (bot && bot.avatar_config) || sp.avatarConfig || "";
        label = botLabel(bot) || sp.botName;
        botId = bot.id;
        podId = bot.pod_id;
      } else {
        label = sp.botName || "Bot";
        headId = normalizeAvatarHead(sp.headId || "ratchet");
        avatarConfig = sp.avatarConfig || "";
      }
    }
  } else if (state.previewAvatarHead) {
    headId = normalizeAvatarHead(state.previewAvatarHead);
    avatarConfig = state.previewAvatarConfig || "";
    const modalNameInput = document.querySelector('#modal-root form[data-form="bot"] input[name="display_name"], #modal-root form[data-form="bot"] input[name="name"]');
    const draftName = modalNameInput ? String(modalNameInput.value || "").trim() : "";
    label = draftName || (sel && !lockedSel && botLabel(sel)) || "Preview";
    isPreview = true;
  } else if (sel && !lockedSel) {
    const ch = resolveBotChannel(sel, all);
    channelNum = ch.channelNum;
    headId = normalizeAvatarHead(sel.avatar_head);
    avatarConfig = sel.avatar_config || "";
    label = botLabel(sel);
    botId = sel.id;
    podId = sel.pod_id;
  }

  // Momentarily pop the corner TV screen larger while a bot TTS summary speaks
  // with the sidebar collapsed (leaving the full sidebar closed).
  const shouldPopNow = Boolean(sp && !isPreview && collapsed);
  if (shouldPopNow) {
    clearAvatarTvPopTimer();
    avatarTvPopped = true;
  } else if (!collapsed) {
    clearAvatarTvPopTimer();
    avatarTvPopped = false;
  } else if (avatarTvPopped && ttsPlayer.queue.length === 0 && !avatarTvPopHoldTimer) {
    avatarTvPopHoldTimer = setTimeout(() => {
      avatarTvPopHoldTimer = null;
      avatarTvPopped = false;
      syncAvatarTVMeta();
    }, 500);
  }
  const popped = Boolean(collapsed && avatarTvPopped);
  document.body.classList.toggle("avatar-tv-speaking-pop", popped);

  // Two-line caption: live transcription while speaking, otherwise the most
  // recently persisted spoken statement for the shown (unlocked) bot.
  let captionText = "";
  let captionLive = false;
  if (sp && !isPreview) {
    captionLive = true;
    captionText = String(ttsPlayer.currentSummary || sp.summary || sp.text || "").trim();
  } else if (!isPreview && botId) {
    captionLive = false;
    const interrupted = state.lastInterruptedCaptionByBot.get(botId);
    if (interrupted) {
      captionText = interrupted;
    } else {
      const bucket = state.speechHistory.get(botId);
      const latest = bucket && bucket.events.length ? bucket.events[bucket.events.length - 1] : null;
      captionText = latest ? String(latest.text || "") : "";
      if (!bucket || !bucket.loaded) ensureSpeechHistoryLoaded(botId);
    }
  }

  tv.syncMeta({
    speaking: Boolean(sp),
    collapsed,
    popped,
    queueDepth: sp ? ttsPlayer.queue.length : 0,
    botId,
    podId,
    label,
    channelNum,
    headId,
    avatarConfig,
    isPreview,
    jumpable: Boolean(sp && !isPreview && botId && botId !== state.selectedBotId),
    botBusy: Boolean(!sp && sel && !lockedSel && isBotActive(sel)),
    captionText,
    captionLive,
    captionBotId: !isPreview ? botId : "",
    captionBotLabel: label,
  });
}

function mountAvatarTV() {
  if (!window.avatarTV) return;
  try {
    window.avatarTV.mount($("#avatar-tv-dock"));
    window.avatarTV.setSampleSpeech(sampleSpeech);
    window.avatarTV.setShaderReportFn(reportAvatarShader);
    window.avatarTV.setSidebarCollapsedCb(() => sidebarCollapsed() && !avatarTvPopped);
    syncAvatarTVMeta();
  } catch {
    /* the TV degrades gracefully */
  }
}

// ---------------------------------------------------------------------------
// 3b. Unread notifications & per-bot Phonon streaming TTS summaries
// ---------------------------------------------------------------------------

function isFinalAssistantReply(msg) {
  return Boolean(
    msg &&
      msg.role === "assistant" &&
      (!msg.event_type || msg.event_type === "assistant_reply") &&
      (!Array.isArray(msg.tool_calls) || msg.tool_calls.length === 0) &&
      String(msg.content || "").trim() !== ""
  );
}

function isUnreadEligibleMessage(msg) {
  if (!msg) return false;
  if (
    msg.event_type === "interview_prompt" ||
    msg.event_type === "error_notice" ||
    msg.event_type === "secret_prompt" ||
    msg.event_type === "user_alert"
  ) {
    return true;
  }
  return isFinalAssistantReply(msg);
}

function hydrateUnreadState() {
  const lastReadRaw = storageGet("ratchet.lastReadSeqByBot");
  if (lastReadRaw) {
    try {
      const obj = JSON.parse(lastReadRaw);
      if (obj && typeof obj === "object" && !Array.isArray(obj)) {
        for (const [k, v] of Object.entries(obj)) {
          const n = Number(v) || 0;
          if (n > 0) state.lastReadSeqByBot.set(k, n);
        }
      }
    } catch {
      /* malformed value: ignore */
    }
  }
  const unreadRaw = storageGet("ratchet.unreadCountByBot");
  if (unreadRaw) {
    try {
      const obj = JSON.parse(unreadRaw);
      if (obj && typeof obj === "object" && !Array.isArray(obj)) {
        for (const [k, v] of Object.entries(obj)) {
          const n = Number(v) || 0;
          if (n > 0) state.unreadCountByBot.set(k, n);
        }
      }
    } catch {
      /* malformed value: ignore */
    }
  }
}

function persistLastReadSeqByBot() {
  const obj = {};
  for (const [k, v] of state.lastReadSeqByBot) obj[k] = v;
  storageSet("ratchet.lastReadSeqByBot", JSON.stringify(obj));
}

function persistUnreadCountByBot() {
  const obj = {};
  for (const [k, v] of state.unreadCountByBot) {
    if (v > 0) obj[k] = v; // omit <=0 entries so storage stays tiny
  }
  storageSet("ratchet.unreadCountByBot", JSON.stringify(obj));
}

function maxSeqInLoadedThread(botId) {
  const thread = getThread(botId);
  let max = 0;
  for (const m of thread.messages || []) {
    if (m && m.seq != null) max = Math.max(max, Number(m.seq) || 0);
  }
  return max;
}

function podThreads(pod) {
  const out = [];
  for (const b of activePodBots(pod)) {
    out.push(b);
    for (const t of nestedTasks(b)) out.push(t);
  }
  return out;
}

function syncUnreadDocumentTitle() {
  let total = 0;
  for (const p of state.pods) {
    if (isPodLocked(p)) continue;
    for (const b of podThreads(p)) total += state.unreadCountByBot.get(b.id) || 0;
  }
  document.title = total > 0 ? `(${total}) Ratchet` : "Ratchet";
}

function markBotRead(botId, minSeq = 0) {
  const prev = state.unreadCountByBot.get(botId) || 0;
  const bot = findBot(botId);
  const maxSeq = Math.max(
    minSeq,
    state.lastReadSeqByBot.get(botId) || 0,
    (bot && bot.latest_reply_seq) || 0,
    maxSeqInLoadedThread(botId)
  );
  state.lastReadSeqByBot.set(botId, maxSeq);
  state.unreadCountByBot.delete(botId);
  persistLastReadSeqByBot();
  persistUnreadCountByBot();
  syncUnreadDocumentTitle();
  if (prev > 0) renderSidebar();
}

function rememberCountedUnread(key) {
  state.countedUnreadSeqs.add(key);
  if (state.countedUnreadSeqs.size > 300) {
    const first = state.countedUnreadSeqs.values().next().value;
    if (first !== undefined) state.countedUnreadSeqs.delete(first);
  }
}

// Reconcile durable unread state against freshly fetched Pods. Must run AFTER
// state.pods is set, locked Pods are purged, and state.selectedBotId is chosen.
function reconcileUnread() {
  for (const pod of state.pods) {
    if (isPodLocked(pod)) continue;
    for (const bot of podThreads(pod)) {
      const latest = Number(bot.latest_reply_seq) || 0;
      if (!state.lastReadSeqByBot.has(bot.id)) {
        // First time this browser has ever seen this bot: baseline to `latest`
        // so historical messages never falsely light up as unread.
        state.lastReadSeqByBot.set(bot.id, latest);
        state.unreadCountByBot.delete(bot.id);
        continue;
      }
      const lastRead = state.lastReadSeqByBot.get(bot.id) || 0;
      if (bot.id === state.selectedBotId && !document.hidden) {
        state.lastReadSeqByBot.set(bot.id, Math.max(lastRead, latest));
        state.unreadCountByBot.delete(bot.id);
      } else if (latest > lastRead && (state.unreadCountByBot.get(bot.id) || 0) === 0) {
        // A background turn finished while the tab was closed or disconnected.
        state.unreadCountByBot.set(bot.id, 1);
      } else if (latest > 0 && latest <= lastRead) {
        state.unreadCountByBot.delete(bot.id);
      }
    }
  }
  persistLastReadSeqByBot();
  persistUnreadCountByBot();
  syncUnreadDocumentTitle();
}

function forgetPodUnread(pod) {
  for (const b of (pod && pod.bots) || []) {
    state.lastReadSeqByBot.delete(b.id);
    state.unreadCountByBot.delete(b.id);
    cancelBotSpeech(b.id);
    for (const t of nestedTasks(b)) {
      state.lastReadSeqByBot.delete(t.id);
      state.unreadCountByBot.delete(t.id);
      cancelBotSpeech(t.id);
    }
  }
  persistLastReadSeqByBot();
  persistUnreadCountByBot();
  syncUnreadDocumentTitle();
}

// --- Phonon TTS voice catalog ----------------------------------------------

const FALLBACK_PHONON_VOICES = [
  "default", "Harper", "Trevor", "Miles", "Zoey", "Juniper", "Everly", "Hadley",
  "Delia", "Easton", "Micah", "Russell", "Preston", "Maeve", "Freya", "Pippa",
  "Elodie-Rose", "Imogen", "Lottie", "Bryony", "Alfie", "Hugh", "Edwin",
  "Spencer", "Toby", "Teddy",
];

function ttsServerEnabled() {
  return Boolean(state.me && state.me.tts_enabled);
}

function ttsDefaultVoice() {
  return (state.me && state.me.tts_default_voice) || "default";
}

async function fetchTtsVoices() {
  try {
    const res = await api("/api/tts/voices");
    const list = res && Array.isArray(res.voices) && res.voices.length ? res.voices : FALLBACK_PHONON_VOICES;
    const voices = list.filter((v) => v !== "default");
    voices.unshift("default");
    state.ttsVoices = voices;
    if (res && Array.isArray(res.styles) && res.styles.length) state.ttsStyles = res.styles;
  } catch {
    state.ttsVoices = FALLBACK_PHONON_VOICES.slice();
  }
  return state.ttsVoices;
}

function renderVoiceOptions(selectedVoice) {
  const voices = state.ttsVoices || FALLBACK_PHONON_VOICES;
  const sel = selectedVoice || "default";
  let opts = voices.map((v) => `<option value="${escAttr(v)}" ${v === sel ? "selected" : ""}>${esc(v)}</option>`).join("");
  // Preserve a custom voice name that isn't in the catalog.
  if (sel !== "default" && !voices.includes(sel)) {
    opts = `<option value="${escAttr(sel)}" selected>${esc(sel)}</option>` + opts;
  }
  return opts;
}

// --- Voice styles (how spoken summaries are written and rendered) -----------

// Used until the preset list arrives from the server.
const FALLBACK_VOICE_STYLES = [{ id: "default", label: "Default", description: "", prompt: "", editable: false, renderer: "tts" }];

function voiceStyles() {
  return state.ttsStyles || FALLBACK_VOICE_STYLES;
}

function findVoiceStyle(id) {
  const want = id || "default";
  return voiceStyles().find((s) => s.id === want) || null;
}

function renderVoiceStyleOptions(selectedStyle) {
  const styles = voiceStyles();
  const sel = selectedStyle || "default";
  let opts = styles.map((s) => `<option value="${escAttr(s.id)}" ${s.id === sel ? "selected" : ""}>${esc(s.label)}</option>`).join("");
  // Preserve the bot's style while the preset list is still loading.
  if (!styles.some((s) => s.id === sel)) {
    opts = `<option value="${escAttr(sel)}" selected>${esc(sel)}</option>` + opts;
  }
  return opts;
}

// Keeps the Bot Settings voice-style selector, its hint, and the style prompt
// box in step: choosing a preset fills the box with that preset's prompt, and
// editing the box turns the selection into the "prompt" (custom) style.
function wireBotVoiceStyle(root, bot) {
  const sel = root.querySelector("#bot-tts-style-select");
  const ta = root.querySelector("#bot-tts-style-prompt");
  const hint = root.querySelector("#bot-tts-style-hint");
  if (!sel || !ta) return;
  let customDraft = (bot && bot.tts_style === "prompt" && bot.tts_style_prompt) || "";
  const sync = () => {
    const style = findVoiceStyle(sel.value);
    if (hint) hint.textContent = style ? style.description : "";
    if (sel.value === "prompt") {
      ta.value = customDraft;
      ta.readOnly = false;
      ta.hidden = false;
      ta.placeholder = "Describe how the bot should speak: length, tone, and what to include. Leave blank to use the default wording.";
      return;
    }
    ta.placeholder = "";
    ta.value = style ? style.prompt || "" : "";
    ta.readOnly = !(style && style.editable);
    ta.hidden = !ta.value;
  };
  sel.addEventListener("change", sync);
  ta.addEventListener("input", () => {
    if (sel.value === "prompt") {
      customDraft = ta.value;
      return;
    }
    const style = findVoiceStyle(sel.value);
    if (!style || !style.editable || ta.value === (style.prompt || "")) return;
    // An edited preset becomes a custom prompt.
    customDraft = ta.value;
    sel.value = "prompt";
    const custom = findVoiceStyle("prompt");
    if (hint) hint.textContent = custom ? custom.description : "";
  });
  sync();
  return () => {
    const current = sel.value || "default";
    sel.innerHTML = renderVoiceStyleOptions(current);
    sel.value = current;
    sync();
  };
}

function safeDecodeURIComponent(s) {
  try {
    return decodeURIComponent(s);
  } catch {
    return s;
  }
}

// --- Streaming 24 kHz PCM Web Audio player & background-aware FIFO queue ----

const ttsPlayer = {
  ctx: null, // shared playback AudioContext — separate from voice.audioCtx
  warmed: false,
  queue: [], // FIFO of {kind, botId, podId, botName, seq, voice, text, label}
  current: null,
  speaking: false,
  currentLabel: "",
  currentSummary: "",
  activeSources: new Set(),
  abortController: null,
  unlockResolvers: [],
  analyser: null, // shared AnalyserNode for real-time lip-sync
  analyserCtx: null, // AudioContext the analyser was created against
  analyserTimeBuf: null,
  analyserFreqBuf: null,
  analyserSeenSignal: 0, // 1 once a real RMS signal has been observed this turn
  speakingSince: 0, // epoch ms when the current item started speaking
  utteranceId: 0, // monotonically increasing per-utterance id
  timeline: null, // per-word spoken timeline (built when an item starts speaking)
};

const ttsAutoSpokenSet = new Set(); // "botId:seq" already auto-spoken (SSE dedupe)
function rememberTtsSpoken(key) {
  ttsAutoSpokenSet.add(key);
  if (ttsAutoSpokenSet.size > 300) {
    const first = ttsAutoSpokenSet.values().next().value;
    if (first !== undefined) ttsAutoSpokenSet.delete(first);
  }
}

// --- Cross-tab primary audio coordinator (single speaker across tabs) --------
const AUDIO_TAB_ID = "tab-" + Date.now().toString(36) + "-" + Math.random().toString(36).slice(2, 10);
const PRIMARY_AUDIO_STORAGE_KEY = "ratchet.primaryAudioTab";
const AUDIO_LEASE_TTL_MS = 6000;
const AUDIO_HEARTBEAT_MS = 2000;
let lastAudioInteractionAt = Date.now();
let audioChannel = null;
let lastClaimedAt = 0;
try {
  if (typeof BroadcastChannel === "function") audioChannel = new BroadcastChannel("ratchet.primary_audio");
} catch {
  /* BroadcastChannel unavailable */
}

function readPrimaryAudioLease() {
  let rec = null;
  try {
    rec = JSON.parse(storageGet(PRIMARY_AUDIO_STORAGE_KEY) || "null");
  } catch {
    return null;
  }
  if (rec && rec.tabId && Date.now() - Number(rec.heartbeatAt || 0) < AUDIO_LEASE_TTL_MS) return rec;
  return null;
}

function claimPrimaryAudioTab(reason) {
  const record = {
    tabId: AUDIO_TAB_ID,
    visible: !document.hidden,
    focused: typeof document.hasFocus === "function" ? document.hasFocus() : true,
    activeAt: lastAudioInteractionAt,
    heartbeatAt: Date.now(),
  };
  storageSet(PRIMARY_AUDIO_STORAGE_KEY, JSON.stringify(record));
  lastClaimedAt = Date.now();
  try {
    if (audioChannel) audioChannel.postMessage({ type: "claim", record });
  } catch {
    /* ignore */
  }
  syncUserMenuAudioStatus();
}

function demoteThisAudioTab() {
  if (ttsPlayer.speaking || ttsPlayer.queue.length > 0) {
    stopTtsPlayback({ clearQueue: true });
  }
  syncUserMenuAudioStatus();
}

// Pure read-only check used by renderHeader() so drawing the header NEVER
// claims the audio lease (which used to re-render the header mid-pointerdown
// and swallow the user-menu item clicks).
function peekIsPrimaryAudioTab() {
  const rec = readPrimaryAudioLease();
  return !rec || rec.tabId === AUDIO_TAB_ID;
}

// Surgical DOM update that flips the "Secondary tab (muted)" status line in
// place without touching #header.innerHTML (which would tear down the open
// #user-menu-popover between mousedown and mouseup).
function syncUserMenuAudioStatus() {
  const el = document.querySelector("[data-audio-tab-status]");
  if (el) el.hidden = peekIsPrimaryAudioTab();
}

function isPrimaryAudioTab() {
  const rec = readPrimaryAudioLease();
  if (!rec) {
    claimPrimaryAudioTab("vacant");
    return true;
  }
  if (rec.tabId === AUDIO_TAB_ID) {
    if (Date.now() - Number(rec.heartbeatAt || 0) > 1500) {
      storageSet(
        PRIMARY_AUDIO_STORAGE_KEY,
        JSON.stringify({
          tabId: AUDIO_TAB_ID,
          visible: !document.hidden,
          focused: typeof document.hasFocus === "function" ? document.hasFocus() : true,
          activeAt: lastAudioInteractionAt,
          heartbeatAt: Date.now(),
        })
      );
    }
    return true;
  }
  if (!document.hidden && typeof document.hasFocus === "function" && document.hasFocus() && !rec.focused) {
    claimPrimaryAudioTab("focused");
    return true;
  }
  if (!document.hidden && !rec.visible) {
    claimPrimaryAudioTab("visible");
    return true;
  }
  return false;
}

function initPrimaryAudioCoordinator() {
  const markActive = () => {
    lastAudioInteractionAt = Date.now();
    claimPrimaryAudioTab("user-active");
  };
  document.addEventListener("pointerdown", markActive, { passive: true });
  document.addEventListener("keydown", markActive);
  document.addEventListener("touchstart", markActive, { passive: true });
  window.addEventListener("focus", markActive);

  document.addEventListener("visibilitychange", () => {
    if (!document.hidden) {
      const rec = readPrimaryAudioLease();
      if (!rec || !rec.visible || (typeof document.hasFocus === "function" && document.hasFocus())) {
        claimPrimaryAudioTab("visible");
      }
    } else {
      const rec = readPrimaryAudioLease();
      if (rec && rec.tabId === AUDIO_TAB_ID) {
        const record = {
          tabId: AUDIO_TAB_ID,
          visible: false,
          focused: false,
          activeAt: rec.activeAt,
          heartbeatAt: Date.now(),
        };
        storageSet(PRIMARY_AUDIO_STORAGE_KEY, JSON.stringify(record));
        try {
          if (audioChannel) audioChannel.postMessage({ type: "hidden", record });
        } catch {
          /* ignore */
        }
      }
    }
  });

  const relinquish = () => {
    const rec = readPrimaryAudioLease();
    if (rec && rec.tabId === AUDIO_TAB_ID) {
      storageRemove(PRIMARY_AUDIO_STORAGE_KEY);
      try {
        if (audioChannel) audioChannel.postMessage({ type: "relinquish", tabId: AUDIO_TAB_ID });
      } catch {
        /* ignore */
      }
    }
  };
  window.addEventListener("pagehide", relinquish);
  window.addEventListener("beforeunload", relinquish);

  const handleMessage = (msg) => {
    if (!msg || typeof msg !== "object") return;
    if (msg.type === "claim") {
      if (msg.record && msg.record.tabId && msg.record.tabId !== AUDIO_TAB_ID) {
        const other = msg.record;
        const selfRec = readPrimaryAudioLease();
        const bothFresh =
          Boolean(selfRec && selfRec.tabId === AUDIO_TAB_ID) &&
          Date.now() - lastClaimedAt < 40 &&
          Date.now() - Number(other.heartbeatAt || 0) < 40;
        if (bothFresh) {
          const aFocused = selfRec.focused ? 1 : 0;
          const bFocused = other.focused ? 1 : 0;
          if (aFocused === bFocused) {
            const aVisible = selfRec.visible ? 1 : 0;
            const bVisible = other.visible ? 1 : 0;
            if (aVisible === bVisible) {
              const aActive = Number(selfRec.activeAt || 0);
              const bActive = Number(other.activeAt || 0);
              if (aActive === bActive) {
                if (AUDIO_TAB_ID < other.tabId) return; // self wins
                demoteThisAudioTab();
                return;
              }
              if (aActive > bActive) return; // self wins
              demoteThisAudioTab();
              return;
            }
            if (aVisible > bVisible) return; // self wins
            demoteThisAudioTab();
            return;
          }
          if (aFocused > bFocused) return; // self wins
          demoteThisAudioTab();
          return;
        }
        demoteThisAudioTab();
      }
    } else if (msg.type === "hidden") {
      if (!document.hidden && msg.record && msg.record.tabId !== AUDIO_TAB_ID) {
        claimPrimaryAudioTab("peer-hidden");
      }
    } else if (msg.type === "spoken") {
      if (msg.key) rememberTtsSpoken(msg.key);
    } else if (msg.type === "relinquish") {
      if (msg.tabId && msg.tabId !== AUDIO_TAB_ID) {
        if (!document.hidden) {
          claimPrimaryAudioTab("peer-relinquish");
        } else {
          const jitter = Math.floor(Math.random() * 41);
          setTimeout(() => {
            if (!readPrimaryAudioLease()) claimPrimaryAudioTab("peer-relinquish-hidden");
          }, jitter);
        }
      }
    }
  };

  try {
    if (audioChannel) audioChannel.onmessage = (ev) => handleMessage(ev.data);
  } catch {
    /* ignore */
  }

  window.addEventListener("storage", (ev) => {
    if (ev.key !== PRIMARY_AUDIO_STORAGE_KEY) return;
    if (!ev.newValue) {
      if (!document.hidden) {
        claimPrimaryAudioTab("peer-relinquish-storage");
      } else {
        const jitter = Math.floor(Math.random() * 41);
        setTimeout(() => {
          if (!readPrimaryAudioLease()) claimPrimaryAudioTab("peer-relinquish-hidden");
        }, jitter);
      }
      return;
    }
    let rec = null;
    try {
      rec = JSON.parse(ev.newValue);
    } catch {
      return;
    }
    if (rec && rec.tabId && rec.tabId !== AUDIO_TAB_ID) handleMessage({ type: "claim", record: rec });
  });

  setInterval(() => {
    const rec = readPrimaryAudioLease();
    if (rec && rec.tabId === AUDIO_TAB_ID) {
      storageSet(
        PRIMARY_AUDIO_STORAGE_KEY,
        JSON.stringify({
          tabId: AUDIO_TAB_ID,
          visible: !document.hidden,
          focused: typeof document.hasFocus === "function" ? document.hasFocus() : false,
          activeAt: rec.activeAt != null ? rec.activeAt : lastAudioInteractionAt,
          heartbeatAt: Date.now(),
        })
      );
    }
  }, AUDIO_HEARTBEAT_MS);

  window.__ratchetAudioTab = {
    get id() {
      return AUDIO_TAB_ID;
    },
    isPrimary: isPrimaryAudioTab,
    claim: () => claimPrimaryAudioTab("manual"),
    readLease: readPrimaryAudioLease,
  };
}

function notifyTtsUnlocked() {
  if (!ttsPlayer.unlockResolvers.length) return;
  const list = ttsPlayer.unlockResolvers.splice(0);
  for (const fn of list) {
    try {
      fn();
    } catch {
      /* no-op */
    }
  }
}

// Create/resume/warm the shared TTS AudioContext synchronously inside a user
// activation gesture (click/pointerup/touchend/keydown/submit) so subsequent
// foreground and background SSE turn summaries play automatically.
function unlockTtsAudioContext() {
  const AC = window.AudioContext || window.webkitAudioContext;
  if (!AC) return null;
  if (!ttsPlayer.ctx) {
    try {
      ttsPlayer.ctx = new AC();
      ttsPlayer.ctx.addEventListener("statechange", () => {
        if (ttsPlayer.ctx && ttsPlayer.ctx.state === "running") notifyTtsUnlocked();
      });
    } catch {
      return null;
    }
  }
  const ctx = ttsPlayer.ctx;
  if (ctx.state === "suspended") {
    ctx
      .resume()
      .then(() => {
        if (ctx.state === "running") notifyTtsUnlocked();
      })
      .catch(() => {});
  } else if (ctx.state === "running") {
    notifyTtsUnlocked();
  }
  if (!ttsPlayer.warmed) {
    try {
      const silent = ctx.createBuffer(1, 1, 22050);
      const src = ctx.createBufferSource();
      src.buffer = silent;
      src.connect(ctx.destination);
      src.start(0);
      ttsPlayer.warmed = true;
    } catch {
      /* ignore warmup errors */
    }
  }
  return ctx;
}

// Async variant used by the FIFO pump. Resumes immediately whenever allowed, or
// waits silently for the user's next interaction without rendering any manual
// click-to-hear button.
async function ensureTtsContext() {
  const AC = window.AudioContext || window.webkitAudioContext;
  if (!AC) return null;
  if (!ttsPlayer.ctx) {
    try {
      ttsPlayer.ctx = new AC();
      ttsPlayer.ctx.addEventListener("statechange", () => {
        if (ttsPlayer.ctx && ttsPlayer.ctx.state === "running") notifyTtsUnlocked();
      });
    } catch {
      return null;
    }
  }
  const ctx = ttsPlayer.ctx;
  if (ctx.state === "running") return ctx;
  try {
    await Promise.race([ctx.resume(), new Promise((res) => setTimeout(res, 350))]);
  } catch {
    /* ignore resume errors */
  }
  if (ctx.state === "running") return ctx;
  await new Promise((resolve) => {
    ttsPlayer.unlockResolvers.push(resolve);
  });
  return ttsPlayer.ctx && ttsPlayer.ctx.state === "running" ? ttsPlayer.ctx : null;
}

function updateTtsSpeakingPill() {
  const prevBtn = $("#bot-tts-preview-btn");
  if (prevBtn) {
    const isPreviewing = Boolean(ttsPlayer.current && ttsPlayer.current.kind === "preview");
    prevBtn.textContent = isPreviewing ? "■ Stop" : "▶ Preview";
  }
  syncAvatarTVMeta();
  syncSpeechHistoryModalState();
  const host = $("#tts-speaking-pill");
  if (!host) return;
  if (ttsPlayer.speaking && ttsPlayer.current) {
    const label = ttsPlayer.currentLabel || "speech";
    const summary = ttsPlayer.currentSummary || "";
    host.hidden = false;
    host.className = "tts-speaking-pill user-menu-tts speaking";
    host.dataset.action = "tts-stop";
    host.innerHTML = `<span>🔊 ${esc(label)}</span><span class="tts-stop">■</span>`;
    host.title = `${summary ? summary + "\n" : ""}Click to stop speech`;
    host.setAttribute("aria-label", `Stop spoken summary for ${label}`);
  } else {
    host.hidden = true;
    host.dataset.action = "";
    host.innerHTML = "";
  }
}

// Lazily create (or recreate, if the AudioContext changed) the shared analyser
// used for real-time lip-sync, and wire it through to the destination so the
// audible output is unchanged.
function getTtsOutputNode(ctx) {
  if (ttsPlayer.analyserCtx !== ctx || !ttsPlayer.analyser) {
    const an = ctx.createAnalyser();
    an.fftSize = 512;
    an.smoothingTimeConstant = 0.42;
    an.connect(ctx.destination);
    ttsPlayer.analyserCtx = ctx;
    ttsPlayer.analyser = an;
    ttsPlayer.analyserTimeBuf = new Uint8Array(an.fftSize);
    ttsPlayer.analyserFreqBuf = new Uint8Array(an.frequencyBinCount);
  }
  return ttsPlayer.analyser;
}

// --- Per-word spoken timeline (synced to live PCM energy / native elapsed) ---

const WORD_PAUSE_WEIGHT_SMALL = 1.2;
const WORD_PAUSE_WEIGHT_LARGE = 2.5;
const SPEECH_WORDS_PER_SEC = 17.5; // rough syllables/sec used to estimate total active time

function stripWordPunct(token) {
  return String(token || "").replace(/^[\s\p{P}\p{S}]+|[\s\p{P}\p{S}]+$/gu, "");
}

function computeWordWeight(token, isFinal) {
  const tok = String(token || "");
  const core = stripWordPunct(tok);
  const probe = core || tok;
  let base;
  if (/^[A-Z]{2,5}$/.test(probe)) {
    // Acronyms like SSH/API are read character-by-character.
    base = probe.length * 2.6;
  } else if (/^[0-9]+$/.test(probe)) {
    // Digit runs like 42 are read digit-by-digit.
    base = probe.length * 2.6;
  } else {
    const syllables = Math.max(1, (probe.match(/[aeiouy]+/gi) || []).length);
    base = 0.8 + probe.length * 0.55 + syllables * 1.1;
  }
  if (isFinal) return base;
  const last = tok.slice(-1);
  if (/[,;:\u2014\u2013]/.test(last)) return base + WORD_PAUSE_WEIGHT_SMALL;
  if (/[.!?\u2026]/.test(last)) return base + WORD_PAUSE_WEIGHT_LARGE;
  return base;
}

function buildSpeechTimeline(text) {
  const tokens = String(text || "").match(/\S+/g) || [];
  const weights = tokens.map((t, i) => computeWordWeight(t, i === tokens.length - 1));
  const totalWeight = weights.reduce((a, b) => a + b, 0) || 1;
  let acc = 0;
  const words = tokens.map((t, i) => {
    const w = weights[i];
    const entry = { text: t, startW: acc, endW: acc + w };
    acc += w;
    return entry;
  });
  return { words, totalWeight };
}

function createSpeechTimeline(text, utteranceId) {
  const built = buildSpeechTimeline(text);
  return {
    utteranceId,
    utteranceKey: utteranceId + "\0" + text,
    words: built.words,
    wordTexts: built.words.map((w) => w.text),
    totalWeight: built.totalWeight,
    frameSec: 0.02,
    samplesPerFrame: 0,
    cumActive: [],
    audioStartTime: null,
    scheduledEndTime: 0,
    readerDone: false,
    seenVoice: false,
    lastVoicedFrame: 0,
    hangover: 0,
    maxRevealedWords: 0,
    nextFrameIndex: 0,
    frameEnergySum: 0,
    frameSampleCount: 0,
  };
}

// Finalize one 20ms energy frame and fold its active-speech contribution into
// the cumulative active-time timeline. `energy` is the summed squared sample
// values and `count` the number of samples in the frame.
function finalizeSpeechFrame(tl, energy, count) {
  const rms = count > 0 ? Math.sqrt(energy / count) : 0;
  const voiced = rms > 0.012;
  if (voiced) {
    tl.seenVoice = true;
    tl.hangover = 3; // ~60ms so voiceless consonants inside words stay active
    tl.lastVoicedFrame = tl.nextFrameIndex;
  }
  let add;
  if (!tl.seenVoice) add = 0;
  else if (voiced || tl.hangover > 0) add = tl.frameSec;
  else add = tl.frameSec * 0.12;
  if (!voiced && tl.hangover > 0) tl.hangover -= 1;
  const prev = tl.cumActive.length ? tl.cumActive[tl.cumActive.length - 1] : 0;
  const frameIdx = tl.nextFrameIndex;
  tl.cumActive[frameIdx] = prev + add;
  tl.nextFrameIndex = frameIdx + 1;
}

function interpolateCumActive(tl, exactFrame) {
  const arr = tl.cumActive;
  if (!arr || arr.length === 0) return 0;
  if (exactFrame <= 0) return 0;
  const idx = Math.floor(exactFrame);
  if (idx >= arr.length - 1) return arr[arr.length - 1];
  const frac = exactFrame - idx;
  return arr[idx] + (arr[idx + 1] - arr[idx]) * frac;
}

function computeSpokenWordCount(tl, nowCtxTime, isNative) {
  if (!tl || !tl.words || tl.words.length === 0) return 0;
  let activeNow;
  let totalActive;
  if (isNative) {
    const elapsed = Math.max(0, (Date.now() - (ttsPlayer.speakingSince || Date.now())) / 1000 - 0.12);
    activeNow = elapsed;
    totalActive = tl.totalWeight / SPEECH_WORDS_PER_SEC;
  } else {
    if (tl.audioStartTime === null || nowCtxTime < tl.audioStartTime) return 0;
    if (tl.readerDone && nowCtxTime >= tl.scheduledEndTime - 0.04) {
      tl.maxRevealedWords = tl.words.length;
      return tl.words.length;
    }
    const exactFrame = (nowCtxTime - tl.audioStartTime) / tl.frameSec;
    activeNow = interpolateCumActive(tl, exactFrame);
    if (!tl.seenVoice || activeNow <= 0) return 0;
    if (tl.readerDone) {
      if (tl.lastVoicedFrame > 0) totalActive = tl.cumActive[tl.lastVoicedFrame] || 0;
      else totalActive = tl.cumActive[tl.cumActive.length - 1] || 0;
    } else {
      const estTotalActive = tl.totalWeight / SPEECH_WORDS_PER_SEC;
      totalActive = Math.max(estTotalActive, activeNow * 1.15);
    }
  }
  if (activeNow <= 0) return tl.maxRevealedWords;
  const progress = Math.min(1, Math.max(0, activeNow / Math.max(0.05, totalActive)));
  let count = 1; // word 0 revealed as soon as activeNow > 0
  for (let i = 1; i < tl.words.length; i++) {
    const w = tl.words[i];
    const thresh = (w.startW + 0.12 * (w.endW - w.startW)) / tl.totalWeight;
    if (progress >= thresh) count = i + 1;
    else break;
  }
  if (count < tl.maxRevealedWords) count = tl.maxRevealedWords;
  tl.maxRevealedWords = Math.max(tl.maxRevealedWords, count);
  return Math.min(tl.maxRevealedWords, tl.words.length);
}

// Live speech sampler consumed by avatarTV's render loop at 20 FPS. Returns
// null when idle; otherwise a snapshot of the current utterance's audio state.
function sampleSpeech() {
  if (!ttsPlayer.speaking || !ttsPlayer.current) return null;
  const item = ttsPlayer.current;
  const tl = ttsPlayer.timeline;
  const wordCount = tl && tl.words && tl.words.length
    ? computeSpokenWordCount(tl, ttsPlayer.nativeSpeaking ? 0 : (ttsPlayer.ctx ? ttsPlayer.ctx.currentTime : 0), Boolean(ttsPlayer.nativeSpeaking))
    : 0;
  const sp = {
    speaking: true,
    hasActiveAudio: ttsPlayer.activeSources.size > 0,
    rms: 0,
    lowBand: 0,
    highBand: 0,
    botId: item.botId || "",
    podId: item.podId || "",
    botName: ttsPlayer.currentLabel || item.botName || item.label || "Bot",
    kind: item.kind || "direct",
    headId: item.headId || "",
    text: ttsPlayer.currentSummary || item.summary || item.text || "",
    queueDepth: ttsPlayer.queue.length,
    analyserDead: false,
    utteranceKey: tl ? tl.utteranceKey : "",
    words: tl && Array.isArray(tl.wordTexts) ? tl.wordTexts : [],
    wordCount,
    totalWords: tl && Array.isArray(tl.wordTexts) ? tl.wordTexts.length : 0,
  };
  if (ttsPlayer.nativeSpeaking) {
    sp.hasActiveAudio = true;
    sp.analyserDead = true;
    return sp;
  }
  if (ttsPlayer.activeSources.size > 0 && ttsPlayer.analyser && ttsPlayer.analyserTimeBuf && ttsPlayer.analyserFreqBuf) {
    const an = ttsPlayer.analyser;
    const timeBuf = ttsPlayer.analyserTimeBuf;
    const freqBuf = ttsPlayer.analyserFreqBuf;
    an.getByteTimeDomainData(timeBuf);
    an.getByteFrequencyData(freqBuf);
    let sum = 0;
    for (let i = 0; i < timeBuf.length; i++) {
      const v = (timeBuf[i] - 128) / 128;
      sum += v * v;
    }
    const rms = Math.sqrt(sum / timeBuf.length);
    sp.rms = rms;
    const sr = ttsPlayer.ctx ? ttsPlayer.ctx.sampleRate : 48000;
    const binW = sr / an.fftSize;
    const lowLo = Math.floor(200 / binW);
    const lowHi = Math.ceil(750 / binW);
    const hiLo = Math.floor(1200 / binW);
    const hiHi = Math.ceil(3400 / binW);
    let low = 0, high = 0;
    for (let i = lowLo; i <= lowHi && i < freqBuf.length; i++) low += freqBuf[i];
    for (let i = hiLo; i <= hiHi && i < freqBuf.length; i++) high += freqBuf[i];
    sp.lowBand = low;
    sp.highBand = high;
    if (rms > 0.011) ttsPlayer.analyserSeenSignal = 1;
    sp.analyserDead = !ttsPlayer.analyserSeenSignal && Date.now() - (ttsPlayer.speakingSince || Date.now()) > 500;
  }
  return sp;
}

// Streams raw 16-bit signed LE mono PCM (24 kHz) into scheduled, gapless
// AudioBufferSourceNodes. Byte alignment is kept exact across arbitrary TCP
// chunk boundaries via a 1-byte leftover carry.
async function streamPcmChunks(resp, controller) {
  const ctx = ttsPlayer.ctx;
  const sampleRate = parseInt(resp.headers.get("X-TTS-Sample-Rate") || "24000", 10) || 24000;
  const tl = ttsPlayer.timeline;
  if (tl) tl.samplesPerFrame = Math.max(1, Math.round(sampleRate * 0.02));
  const rawSummary = resp.headers.get("X-TTS-Summary");
  if (rawSummary) {
    const decoded = safeDecodeURIComponent(rawSummary);
    if (decoded !== ttsPlayer.currentSummary) {
      ttsPlayer.currentSummary = decoded;
      // The server may normalize the summary text; rebuild per-word weights so
      // the caption tracks the text that is actually being spoken.
      if (tl && ttsPlayer.current && ttsPlayer.current.kind !== "preview") {
        const rebuilt = buildSpeechTimeline(decoded);
        tl.words = rebuilt.words;
        tl.wordTexts = rebuilt.words.map((w) => w.text);
        tl.totalWeight = rebuilt.totalWeight;
        tl.utteranceKey = tl.utteranceId + "\0" + decoded;
      }
    }
    updateTtsSpeakingPill();
  }
  if (!resp.body || !resp.body.getReader) throw new Error("TTS response has no streaming body");
  const reader = resp.body.getReader();
  const sources = new Set();
  ttsPlayer.activeSources = sources;
  let leftover = null;
  let nextStartTime = Math.max(ctx.currentTime + 0.025, ctx.currentTime);
  let readerDone = false;
  let finished = false;
  let resolveFinished;
  const finishedPromise = new Promise((res) => {
    resolveFinished = () => {
      if (finished) return;
      finished = true;
      res();
    };
  });
  const onSourceEnded = () => {
    if (readerDone && sources.size === 0) resolveFinished();
  };
  const samplesPerFrame = tl ? tl.samplesPerFrame : Math.max(1, Math.round(sampleRate * 0.02));
  try {
    for (;;) {
      if (controller.signal.aborted) {
        readerDone = true;
        break;
      }
      const { value, done } = await reader.read();
      let bytes = null;
      if (value) {
        if (leftover && leftover.length) {
          const combined = new Uint8Array(leftover.length + value.length);
          combined.set(leftover, 0);
          combined.set(value, leftover.length);
          bytes = combined;
          leftover = null;
        } else {
          bytes = value;
        }
      } else if (leftover && leftover.length) {
        bytes = leftover;
        leftover = null;
      }
      if (bytes && bytes.length) {
        let aligned = bytes;
        if (aligned.length % 2 !== 0) {
          leftover = aligned.slice(aligned.length - 1); // 1-byte carry for 16-bit alignment
          aligned = aligned.slice(0, aligned.length - 1);
        }
        const sampleCount = aligned.byteLength >> 1;
        if (sampleCount > 0) {
          const floats = new Float32Array(sampleCount);
          const dv = new DataView(aligned.buffer, aligned.byteOffset, aligned.byteLength);
          const startAt = Math.max(ctx.currentTime + 0.025, nextStartTime);
          if (tl) {
            if (tl.audioStartTime === null) {
              tl.audioStartTime = startAt;
            } else {
              // Network stall: fill the scheduling gap with silent frames so
              // frame indices stay aligned with (ctx.currentTime - audioStartTime).
              const gapSec = startAt - nextStartTime;
              if (gapSec > 0) {
                const gapFrames = Math.round(gapSec / tl.frameSec);
                for (let g = 0; g < gapFrames; g++) finalizeSpeechFrame(tl, 0, samplesPerFrame);
              }
            }
          }
          // Convert int16 -> float while folding energy into 20ms frames.
          let fEnergy = tl ? tl.frameEnergySum : 0;
          let fCount = tl ? tl.frameSampleCount : 0;
          for (let i = 0; i < sampleCount; i++) {
            const s = dv.getInt16(i * 2, true) / 32768;
            floats[i] = s;
            fEnergy += s * s;
            fCount += 1;
            if (fCount >= samplesPerFrame) {
              if (tl) finalizeSpeechFrame(tl, fEnergy, fCount);
              fEnergy = 0;
              fCount = 0;
            }
          }
          if (tl) {
            tl.frameEnergySum = fEnergy;
            tl.frameSampleCount = fCount;
          }
          // Populate the AudioBuffer BEFORE assigning src.buffer: per Web Audio
          // "acquire the content", assigning src.buffer snapshots the channel
          // data immediately (e.g. in Firefox), so writing after plays silence.
          const audioBuf = ctx.createBuffer(1, sampleCount, sampleRate);
          audioBuf.getChannelData(0).set(floats);
          const src = ctx.createBufferSource();
          src.buffer = audioBuf;
          src.connect(getTtsOutputNode(ctx));
          src.start(startAt);
          nextStartTime = startAt + audioBuf.duration;
          if (tl) tl.scheduledEndTime = nextStartTime;
          sources.add(src);
          src.onended = () => {
            sources.delete(src);
            onSourceEnded();
          };
        }
      }
      if (done) {
        readerDone = true;
        break;
      }
    }
  } catch (err) {
    if (err && err.name === "AbortError") {
      /* aborted by stopTtsPlayback: leave silently */
    }
  }
  readerDone = true;
  if (tl) {
    if (tl.frameSampleCount > 0) {
      finalizeSpeechFrame(tl, tl.frameEnergySum, tl.frameSampleCount);
      tl.frameEnergySum = 0;
      tl.frameSampleCount = 0;
    }
    tl.readerDone = true;
  }
  if (sources.size === 0) resolveFinished();
  return finishedPromise;
}

async function playTtsItem(item) {
  const controller = new AbortController();
  ttsPlayer.abortController = controller;
  let resp;
  try {
    if (item.kind === "preview" || item.kind === "direct" || item.kind === "audition") {
      const speakPayload = { text: item.text, voice: item.voice || undefined };
      if (item.skipPronunciations) speakPayload.skip_pronunciations = true;
      resp = await fetch("/api/tts/speak", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(speakPayload),
        signal: controller.signal,
      });
    } else {
      resp = await fetch(`/api/bots/${encodeURIComponent(item.botId)}/messages/${encodeURIComponent(item.seq)}/speech`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(item.voice ? { voice: item.voice } : {}),
        signal: controller.signal,
      });
    }
  } catch (err) {
    if (err && err.name === "AbortError") return;
    throw err;
  }
  if (resp.status === 423) {
    toast("Pod is locked — cannot speak summary", "error");
    return;
  }
  if (!resp.ok) {
    let msg = `${resp.status} ${resp.statusText}`;
    try {
      const j = await resp.json();
      if (j && (j.error || j.message)) msg = j.error || j.message;
    } catch {
      /* not json */
    }
    throw new Error(msg);
  }
  await streamPcmChunks(resp, controller);
}

const TTS_LIVE_MAX_AGE_MS = 15000;
const TTS_READ_ALOUD_MAX_AGE_MS = 10 * 60 * 1000;

function parseTtsPayloadTs(payload) {
  if (!payload || !payload.ts) return 0;
  const ms = Date.parse(String(payload.ts));
  return Number.isFinite(ms) ? ms : 0;
}

function isTtsEventStale(payload) {
  const ts = parseTtsPayloadTs(payload);
  return ts > 0 && Date.now() - ts > TTS_LIVE_MAX_AGE_MS;
}

function pruneStaleTtsQueue(opts = {}) {
  if (!ttsPlayer.queue.length) return;
  const now = Date.now();
  const dropAllAuto = Boolean(opts.dropAllAuto);
  ttsPlayer.queue = ttsPlayer.queue.filter((it) => {
    if (!it || it.kind === "preview" || it.kind === "audition") return true;
    if (dropAllAuto) return false;
    const refTs = it.eventTs || it.enqueuedAt || 0;
    // A reply being read aloud (verbose style) queues faster than it plays;
    // its chunks were live when enqueued and must not expire while waiting.
    if (it.phase === "read") return refTs > 0 && now - refTs <= TTS_READ_ALOUD_MAX_AGE_MS;
    return refTs > 0 && now - refTs <= TTS_LIVE_MAX_AGE_MS;
  });
}

let ttsPumping = false;
async function ttsPump() {
  if (ttsPumping) return;
  ttsPumping = true;
  try {
    while (ttsPlayer.queue.length) {
      pruneStaleTtsQueue();
      if (!ttsPlayer.queue.length) break;
      const ctx = await ensureTtsContext();
      if (!ctx) break;
      // Re-prune after waiting on AudioContext unlock: never replay a backlog
      // that accumulated while audio was suspended or the phone was asleep.
      pruneStaleTtsQueue();
      if (!ttsPlayer.queue.length) break;
      if (ttsPlayer.queue[0] && ttsPlayer.queue[0].kind !== "preview" && ttsPlayer.queue[0].kind !== "audition") {
        if (Date.now() - lastClaimedAt < 35) {
          await new Promise((r) => setTimeout(r, 25));
        }
        if (!isPrimaryAudioTab()) {
          demoteThisAudioTab();
          break;
        }
      }
      const item = ttsPlayer.queue.shift();
      ttsPlayer.current = item;
      ttsPlayer.speaking = true;
      ttsPlayer.currentLabel = item.botName || item.label || "";
      ttsPlayer.currentSummary = item.summary || item.text || "";
      ttsPlayer.speakingSince = Date.now();
      ttsPlayer.analyserSeenSignal = 0;
      ttsPlayer.utteranceId = (ttsPlayer.utteranceId || 0) + 1;
      ttsPlayer.timeline = createSpeechTimeline(ttsPlayer.currentSummary, ttsPlayer.utteranceId);
      updateTtsSpeakingPill();
      try {
        await playTtsItem(item);
      } catch (err) {
        if (!(err && err.name === "AbortError")) toast(err.message || "TTS playback failed", "error");
      } finally {
        // A naturally-completed live summary clears any earlier interrupted caption.
        if (ttsPlayer.current === item && item.botId && item.kind !== "preview" && item.kind !== "audition") {
          state.lastInterruptedCaptionByBot.delete(item.botId);
        }
        ttsPlayer.current = null;
        ttsPlayer.speaking = false;
        ttsPlayer.currentLabel = "";
        ttsPlayer.currentSummary = "";
        ttsPlayer.abortController = null;
        ttsPlayer.activeSources.clear();
        ttsPlayer.timeline = null;
        updateTtsSpeakingPill();
      }
    }
  } finally {
    ttsPumping = false;
  }
}

function stopTtsPlayback(opts = {}) {
  // Capture the words actually spoken so far when interrupting a live summary,
  // so the idle caption can show the last word he said before being stopped.
  const tl = ttsPlayer.timeline;
  const cur = ttsPlayer.current;
  if (
    tl &&
    cur &&
    cur.kind !== "preview" &&
    cur.kind !== "audition" &&
    cur.botId &&
    tl.maxRevealedWords > 0 &&
    tl.maxRevealedWords < tl.words.length
  ) {
    const spoken = tl.words.slice(0, tl.maxRevealedWords).map((w) => w.text).join(" ");
    if (spoken) state.lastInterruptedCaptionByBot.set(cur.botId, spoken);
  }
  if (ttsPlayer.abortController) {
    try {
      ttsPlayer.abortController.abort();
    } catch {
      /* no-op */
    }
    ttsPlayer.abortController = null;
  }
  for (const src of ttsPlayer.activeSources) {
    try {
      src.stop();
    } catch {
      /* no-op */
    }
  }
  ttsPlayer.activeSources.clear();
  if (opts.clearQueue !== false) {
    ttsPlayer.queue = [];
    clearAvatarTvPopTimer();
    avatarTvPopped = false;
  }
  if (ttsPlayer.nativeSpeaking || (twaMessagePort && twaNativeTtsAvailable)) {
    stopTwaNativeTts();
  }
  notifyTtsUnlocked();
  ttsPlayer.current = null;
  ttsPlayer.speaking = false;
  ttsPlayer.nativeSpeaking = false;
  ttsPlayer.currentLabel = "";
  ttsPlayer.currentSummary = "";
  ttsPlayer.timeline = null;
  updateTtsSpeakingPill();
}

function cancelBotSpeech(botId) {
  ttsPlayer.queue = ttsPlayer.queue.filter((it) => it.botId !== botId);
  if (ttsPlayer.current && ttsPlayer.current.botId === botId) stopTtsPlayback({ clearQueue: false });
}

function cancelPodSpeech(podId) {
  ttsPlayer.queue = ttsPlayer.queue.filter((it) => it.podId !== podId);
  if (ttsPlayer.current && ttsPlayer.current.podId === podId) stopTtsPlayback({ clearQueue: false });
}

function enqueueTtsCue(bot, payload) {
  if (!bot || !payload) return;
  if (!isPrimaryAudioTab()) return;
  // Live-only: never speak backlog cues drained from a stale/frozen socket or
  // while restoring state, and never pile up cues while hidden with suspended audio.
  if (isTtsEventStale(payload)) return;
  if (sseRestoring || state.syncingOnResume || state.sse !== "open") return;
  if (document.hidden && (!ttsPlayer.ctx || ttsPlayer.ctx.state !== "running")) return;
  const text = String(payload.text || "").trim();
  if (!text) return;
  const voiceName = String(payload.voice || bot.tts_voice || "").trim();
  // Read-aloud chunks (verbose style) are keyed by their speech-event ID: the
  // same sentence may legitimately be spoken again later in a long reply.
  const dedupeKey =
    payload.phase === "read" && payload.id
      ? `${bot.id}:read:${payload.id}`
      : `${bot.id}:${payload.seq || 0}:${payload.phase || "cue"}:${text}`;
  if (ttsAutoSpokenSet.has(dedupeKey)) return;
  rememberTtsSpoken(dedupeKey);
  try {
    if (audioChannel) audioChannel.postMessage({ type: "spoken", key: dedupeKey });
  } catch {
    /* ignore */
  }
  const now = Date.now();
  const eventTs = parseTtsPayloadTs(payload) || now;
  const item = {
    kind: "direct",
    botId: bot.id,
    podId: bot.pod_id,
    botName: bot.display_name || bot.name,
    seq: payload.seq || 0,
    phase: payload.phase || "",
    voice: voiceName === "default" ? "" : voiceName,
    text,
    summary: text,
    enqueuedAt: now,
    eventTs,
    headId: normalizeAvatarHead(bot.avatar_head),
    avatarConfig: bot.avatar_config || "",
  };
  // Inside the verified Android TWA, route live foreground TTS through native
  // Kotlin (BackgroundVoiceService) so it plays on Android's dedicated
  // Assistant volume stream rather than Chromium WebAudio's Media stream.
  if (useTwaNativeTts()) {
    if (document.hidden) return; // Background pushes already speak via RatchetPushReceiver.
    if (sendTwaNativeTts(item)) return;
  }
  ttsPlayer.queue.push(item);
  ttsPump();
}

// ---------------------------------------------------------------------------
// Per-bot spoken-statement history (live SSE capture + lazy backend fetch)
// ---------------------------------------------------------------------------

function getSpeechBucket(botId) {
  if (!state.speechHistory.has(botId)) {
    state.speechHistory.set(botId, { events: [], hasMore: false, loaded: false, loading: false, loadingOlder: false });
  }
  return state.speechHistory.get(botId);
}

function speechEntryKey(ev) {
  if (!ev) return "";
  return ev.id ? "id:" + ev.id : "tmp:" + (ev.created_at || "") + ":" + (ev.phase || "") + ":" + (ev.text || "");
}

function normalizeSpeechEntry(ev) {
  return {
    id: Number(ev.id) || 0,
    bot_id: ev.bot_id || "",
    pod_id: ev.pod_id || "",
    text: String(ev.text ?? ""),
    voice: String(ev.voice ?? ""),
    phase: String(ev.phase ?? ""),
    seq: Number(ev.seq) || 0,
    created_at: ev.created_at || new Date().toISOString(),
  };
}

function sortSpeechEvents(events) {
  events.sort((a, b) => {
    const ai = Number(a.id) > 0 ? Number(a.id) : Infinity;
    const bi = Number(b.id) > 0 ? Number(b.id) : Infinity;
    if (ai !== bi) return ai - bi;
    const at = a.created_at ? Date.parse(String(a.created_at)) : 0;
    const bt = b.created_at ? Date.parse(String(b.created_at)) : 0;
    return at - bt;
  });
}

function mergeSpeechEvents(botId, incomingEvents) {
  const bucket = getSpeechBucket(botId);
  if (!Array.isArray(incomingEvents) || incomingEvents.length === 0) return bucket;
  for (const inc of incomingEvents) {
    if (!inc || typeof inc !== "object") continue;
    const incId = Number(inc.id) || 0;
    const incText = String(inc.text ?? "");
    const incPhase = String(inc.phase ?? "");
    const incTs = inc.created_at ? Date.parse(String(inc.created_at)) : NaN;

    if (incId > 0) {
      // A server-persisted event: replace an identical already-present id, or
      // promote a matching live/local entry (id==0) with the same text+phase
      // recorded within ~15 seconds.
      const existingIdx = bucket.events.findIndex((e) => Number(e.id) === incId);
      if (existingIdx >= 0) {
        bucket.events[existingIdx] = normalizeSpeechEntry(inc);
        continue;
      }
      const localIdx = bucket.events.findIndex((e) => {
        if (Number(e.id) > 0) return false;
        if (String(e.phase ?? "") !== incPhase) return false;
        if (String(e.text ?? "") !== incText) return false;
        const eTs = e.created_at ? Date.parse(String(e.created_at)) : NaN;
        if (Number.isFinite(eTs) && Number.isFinite(incTs)) {
          return Math.abs(incTs - eTs) <= 15000;
        }
        return true; // no timestamps: still collapse on exact text+phase match
      });
      if (localIdx >= 0) bucket.events.splice(localIdx, 1);
      bucket.events.push(normalizeSpeechEntry(inc));
      continue;
    }

    // Live/local entry: dedupe by created_at + phase + text.
    const dup = bucket.events.some((e) => {
      if (String(e.created_at ?? "") !== String(inc.created_at ?? "")) return false;
      if (String(e.phase ?? "") !== incPhase) return false;
      return String(e.text ?? "") === incText;
    });
    if (!dup) bucket.events.push(normalizeSpeechEntry(inc));
  }
  sortSpeechEvents(bucket.events);
  return bucket;
}

function recordLiveSpeechEvent(bot, payload) {
  if (!bot || !payload) return;
  const text = String(payload.text || "").trim();
  if (!text) return;
  // A fresh live statement supersedes any earlier interrupted caption.
  state.lastInterruptedCaptionByBot.delete(bot.id);
  const entry = {
    id: Number(payload.id) || 0,
    bot_id: bot.id,
    pod_id: bot.pod_id,
    text,
    voice: String(payload.voice || bot.tts_voice || ""),
    phase: String(payload.phase || ""),
    seq: Number(payload.seq) || 0,
    created_at: payload.ts || new Date().toISOString(),
  };
  mergeSpeechEvents(bot.id, [entry]);
  syncAvatarTVMeta();
  if (state.speechHistoryModalBotId === bot.id) syncSpeechHistoryModalList();
}

async function loadSpeechHistory(botId, opts = {}) {
  const { beforeId = 0, limit = 100, force = false } = opts || {};
  const bot = findBot(botId);
  if (!bot) return false;
  const pod = findPodForBot(botId);
  if (pod && isPodLocked(pod)) return false;
  const bucket = getSpeechBucket(botId);
  if (bucket.loading || bucket.loadingOlder) return false;
  if (!force && beforeId === 0 && bucket.loaded) return true;
  if (beforeId > 0) bucket.loadingOlder = true;
  else bucket.loading = true;
  try {
    const oldestBefore = bucket.events.length ? Number(bucket.events[0].id) || 0 : 0;
    const qs = `limit=${limit}${beforeId > 0 ? `&before_id=${beforeId}` : ""}`;
    const res = await api(`/api/bots/${encodeURIComponent(botId)}/speech?${qs}`);
    const returned = res && Array.isArray(res.events) ? res.events : [];
    const firstReturned = returned.length ? Number(returned[0].id) || 0 : 0;
    if (returned.length) mergeSpeechEvents(botId, returned);
    if (beforeId > 0 || !bucket.loaded) {
      bucket.hasMore = Boolean(res && res.has_more);
    } else if (!(oldestBefore > 0 && firstReturned > 0 && oldestBefore < firstReturned)) {
      bucket.hasMore = Boolean(res && res.has_more);
    }
    bucket.loaded = true;
  } catch (e) {
    // A locked Pod 423s; drop any plaintext we might hold for it.
    if (e && e.status === 423) {
      state.speechHistory.delete(botId);
      if (state.speechHistoryModalBotId === botId) closeModal();
    }
    return false;
  } finally {
    bucket.loading = false;
    bucket.loadingOlder = false;
  }
  syncAvatarTVMeta();
  if (state.speechHistoryModalBotId === botId) {
    syncSpeechHistoryModalList({ preserveScroll: beforeId > 0 });
  }
  return true;
}

function ensureSpeechHistoryLoaded(botId) {
  if (!botId) return;
  const bot = findBot(botId);
  if (!bot) return;
  const pod = findPodForBot(botId);
  if (pod && isPodLocked(pod)) return;
  const bucket = getSpeechBucket(botId);
  if (bucket.loaded || bucket.loading || bucket.loadingOlder) return;
  void loadSpeechHistory(botId);
}

async function loadOlderSpeechHistory(botId) {
  const bucket = getSpeechBucket(botId);
  if (!bucket.hasMore || bucket.loadingOlder || bucket.loading) return;
  const oldest = bucket.events[0];
  const beforeId = oldest && Number(oldest.id) > 0 ? Number(oldest.id) : 0;
  if (!beforeId) return;
  const promise = loadSpeechHistory(botId, { beforeId, limit: 100 });
  syncSpeechHistoryModalList({ preserveScroll: true }); // reflect "Loading older…" without jumping
  await promise;
}

function renderSpeechLogRowHTML(botId, ev) {
  const key = speechEntryKey(ev);
  const isPlaying = Boolean(
    ttsPlayer.speaking &&
      ttsPlayer.current &&
      ttsPlayer.current.kind === "audition" &&
      ttsPlayer.current.speechKey === key
  );
  const fullTime = fmtFullWhen(ev.created_at);
  const shortTime = fmtShortWhen(ev.created_at);
  const voice = String(ev.voice || "");
  return `
    <button type="button" class="speech-log-row ${isPlaying ? "is-playing" : ""}" data-action="audition-speech" data-bot-id="${escAttr(botId)}" data-speech-key="${escAttr(key)}" title="${escAttr(fullTime)}">
      <span class="speech-log-play" aria-hidden="true">${isPlaying ? "■" : "▶"}</span>
      <span class="speech-log-meta">
        <span class="speech-log-time" title="${escAttr(fullTime)}">${esc(shortTime)}</span>
        ${voice ? `<span class="speech-log-voice">${esc(voice)}</span>` : ""}
      </span>
      <span class="speech-log-text">${esc(ev.text)}</span>
    </button>`;
}

function renderSpeechLogListHTML(botId, bucket) {
  if (!bucket.loaded && bucket.loading && bucket.events.length === 0) {
    return `<div class="speech-log-empty">Loading spoken history…</div>`;
  }
  if (bucket.events.length === 0) {
    return `<div class="speech-log-empty">No spoken statements yet.</div>`;
  }
  const parts = [];
  if (bucket.hasMore) {
    parts.push(
      bucket.loadingOlder
        ? `<div class="speech-log-older-loading">Loading older…</div>`
        : `<button type="button" class="speech-log-older" data-action="load-older-speech" data-bot-id="${escAttr(botId)}">Load older statements</button>`
    );
  }
  for (const ev of bucket.events) parts.push(renderSpeechLogRowHTML(botId, ev));
  return parts.join("");
}

function updateSpeechLogToolbar(botId, modal) {
  const bucket = getSpeechBucket(botId);
  const countEl = modal.querySelector("#speech-log-count");
  const stopBtn = modal.querySelector(".speech-log-stop");
  if (countEl) countEl.textContent = `${bucket.events.length} statement${bucket.events.length === 1 ? "" : "s"}`;
  if (stopBtn) {
    const speaking = Boolean(ttsPlayer.speaking && ttsPlayer.current);
    stopBtn.hidden = !speaking;
    stopBtn.disabled = !speaking;
  }
}

function syncSpeechHistoryModalList(opts = {}) {
  const botId = state.speechHistoryModalBotId;
  if (!botId) return;
  const modal = document.querySelector(".speech-log-modal");
  if (!modal) return;
  const body = modal.querySelector(".modal-body");
  const listEl = modal.querySelector("#speech-log-list");
  const bucket = getSpeechBucket(botId);
  const prevScrollHeight = body ? body.scrollHeight : 0;
  const prevScrollTop = body ? body.scrollTop : 0;
  const wasNearBottom = body ? prevScrollHeight - prevScrollTop - body.clientHeight < 96 : false;
  if (listEl) listEl.innerHTML = renderSpeechLogListHTML(botId, bucket);
  updateSpeechLogToolbar(botId, modal);
  if (body) {
    if (opts.preserveScroll) {
      body.scrollTop = prevScrollTop + (body.scrollHeight - prevScrollHeight);
    } else if (opts.scrollToBottom || wasNearBottom) {
      body.scrollTop = body.scrollHeight;
    }
  }
}

function syncSpeechHistoryModalState() {
  const botId = state.speechHistoryModalBotId;
  if (!botId) return;
  const modal = document.querySelector(".speech-log-modal");
  if (!modal) return;
  const playingKey =
    ttsPlayer.speaking && ttsPlayer.current && ttsPlayer.current.kind === "audition"
      ? ttsPlayer.current.speechKey || ""
      : "";
  modal.querySelectorAll(".speech-log-row").forEach((row) => {
    const active = Boolean(playingKey && row.dataset.speechKey === playingKey);
    row.classList.toggle("is-playing", active);
    const play = row.querySelector(".speech-log-play");
    if (play) play.textContent = active ? "■" : "▶";
  });
  updateSpeechLogToolbar(botId, modal);
}

function openSpeechHistoryModal(botId) {
  const bot = findBot(botId);
  if (!bot) return;
  const pod = findPodForBot(botId);
  if (pod && isPodLocked(pod)) {
    toast("Pod is locked", "error");
    return;
  }
  const bucket = getSpeechBucket(bot.id);
  const hint = ttsServerEnabled()
    ? "Click any statement to audition it again."
    : "TTS is not configured on this server.";
  const bodyHTML = `
    <div class="speech-log-toolbar">
      <div class="speech-log-hint">${esc(hint)}</div>
      <div class="speech-log-toolbar-right">
        <span class="speech-log-count" id="speech-log-count"></span>
        <button type="button" class="speech-log-stop" data-action="tts-stop" hidden>■ Stop</button>
      </div>
    </div>
    <div id="speech-log-list"></div>`;
  openModal(`Spoken History · ${bot.display_name || bot.name}`, bodyHTML, {
    wide: true,
    className: "speech-log-modal",
    onMount(root, modal) {
      state.speechHistoryModalBotId = bot.id;
      // Kick off a forced refresh after mounting so any loading state renders cleanly.
      void loadSpeechHistory(bot.id, { force: true });
      const body = modal.querySelector(".modal-body");
      const listEl = modal.querySelector("#speech-log-list");
      if (listEl) listEl.innerHTML = renderSpeechLogListHTML(bot.id, bucket);
      updateSpeechLogToolbar(bot.id, modal);
      if (body) {
        body.scrollTop = body.scrollHeight;
        requestAnimationFrame(() => {
          if (state.speechHistoryModalBotId === bot.id) body.scrollTop = body.scrollHeight;
        });
        body.addEventListener("scroll", () => {
          if (body.scrollTop < 72) {
            const b = getSpeechBucket(bot.id);
            if (b.hasMore && !b.loadingOlder && !b.loading) void loadOlderSpeechHistory(bot.id);
          }
        });
      }
    },
  });
}

function auditionSpeechFromEl(el) {
  const botId = el.dataset.botId;
  const speechKey = el.dataset.speechKey;
  const bot = findBot(botId);
  if (!bot || !speechKey) return;
  const bucket = getSpeechBucket(botId);
  const entry = bucket.events.find((e) => speechEntryKey(e) === speechKey);
  if (!entry) return;
  if (!ttsServerEnabled()) {
    toast("Text-to-speech is not configured on this server", "error");
    return;
  }
  if (
    ttsPlayer.speaking &&
    ttsPlayer.current &&
    ttsPlayer.current.kind === "audition" &&
    ttsPlayer.current.speechKey === speechKey
  ) {
    stopTtsPlayback({ clearQueue: true });
    return;
  }
  auditionSpeechEntry(bot, entry, speechKey);
}

function auditionSpeechEntry(bot, entry, speechKey) {
  claimPrimaryAudioTab("audition");
  stopTtsPlayback({ clearQueue: true });
  const voice =
    entry.voice && entry.voice !== "default"
      ? entry.voice
      : bot.tts_voice && bot.tts_voice !== "default"
        ? bot.tts_voice
        : "";
  const item = {
    kind: "audition",
    speechKey,
    botId: bot.id,
    podId: bot.pod_id,
    botName: bot.display_name || bot.name,
    label: bot.display_name || bot.name,
    seq: entry.seq || 0,
    phase: entry.phase || "",
    voice,
    text: entry.text,
    summary: entry.text,
    headId: normalizeAvatarHead(bot.avatar_head),
    avatarConfig: bot.avatar_config || "",
  };
  if (useTwaNativeTts() && sendTwaNativeTts(item)) return;
  unlockTtsAudioContext();
  ttsPlayer.queue = [item];
  ttsPump();
}

function purgeSpeechHistoryForPod(podId) {
  const pod = state.pods.find((p) => p.id === podId);
  const bots = (pod && pod.bots) || [];
  for (const bot of bots) {
    state.speechHistory.delete(bot.id);
    state.lastInterruptedCaptionByBot.delete(bot.id);
    if (state.speechHistoryModalBotId === bot.id) {
      state.speechHistoryModalBotId = "";
      closeModal();
    }
  }
}

function playTtsCustomText(text, voice, opts = {}) {
  const clean = String(text || "").trim();
  if (!clean) return;
  const sel = selectedBot();
  const label = (sel && (sel.display_name || sel.name)) || "Ratchet";
  claimPrimaryAudioTab("preview");
  stopTtsPlayback({ clearQueue: true });
  const item = {
    kind: "preview",
    botId: (sel && sel.id) || "",
    podId: (sel && sel.pod_id) || "",
    botName: label,
    label,
    seq: 0,
    voice: voice === "default" || !voice ? "" : voice,
    text: clean,
    summary: clean,
    skipPronunciations: Boolean(opts.skipPronunciations),
    headId: normalizeAvatarHead(sel && sel.avatar_head),
    avatarConfig: (sel && sel.avatar_config) || state.previewAvatarConfig || "",
  };
  if (!opts.skipPronunciations && useTwaNativeTts() && sendTwaNativeTts(item)) {
    return;
  }
  unlockTtsAudioContext();
  ttsPlayer.queue = [item];
  ttsPump();
}

function playTtsPreview(voice, displayName, headId, avatarConfig) {
  const label = displayName || "Ratchet";
  claimPrimaryAudioTab("preview");
  stopTtsPlayback({ clearQueue: true });
  const item = {
    kind: "preview",
    botId: "",
    podId: "",
    botName: label,
    label,
    seq: 0,
    voice: voice === "default" || !voice ? "" : voice,
    text: `Hello! I am ${label}, ready to give you brief spoken updates.`,
    summary: `Hello! I am ${label}, ready to give you brief spoken updates.`,
    headId: normalizeAvatarHead(headId),
    avatarConfig: avatarConfig || state.previewAvatarConfig || "",
  };
  if (useTwaNativeTts() && sendTwaNativeTts(item)) {
    return;
  }
  unlockTtsAudioContext();
  ttsPlayer.queue = [item];
  ttsPump();
}

// --- Composer Input settings popover (voice + spoken summaries) ------------

function composerSettingsActive(bot) {
  return voiceAutoSend() || pushToTalkEnabled() || Boolean(bot && bot.tts_enabled && ttsServerEnabled());
}

function renderComposerSettingsMenu(bot) {
  const autoOn = voiceAutoSend();
  const pttOn = pushToTalkEnabled();
  const sttOn = sttEnabled();
  const autoSub = sttOn
    ? "Send automatically after voice transcription"
    : "Send automatically after voice transcription (voice input not configured)";
  const touchLike = isMobileDrawerViewport() || (typeof window.matchMedia === "function" && window.matchMedia("(pointer: coarse)").matches);
  const pttTitle = touchLike ? "🎙 Push to talk" : "🎙 Push to talk (Space)";
  const pttSub = sttOn
    ? (twaMessagePort
        ? "Hold 🎙 mic button or Volume Up/Down to talk (quick tap still adjusts volume)"
        : touchLike
          ? "Hold 🎙 mic button to talk (or Spacebar with keyboard)"
          : "Hold Spacebar when unfocused to talk (Esc unfocuses input)")
    : "Hold to talk (voice input not configured)";
  const ttsOn = ttsServerEnabled();
  const botTts = Boolean(bot && bot.tts_enabled);
  return `
    <div class="composer-popover-title">Input settings</div>
    <button type="button" class="composer-menu-toggle voice-auto ${autoOn ? "active" : ""}" data-action="voice-auto-send" role="switch" aria-checked="${autoOn ? "true" : "false"}">
      <span class="mi-main"><span>⚡ Auto-send</span><span class="mi-sub">${autoSub}</span></span>
      <span class="mi-switch"><span class="mi-switch-knob"></span></span>
    </button>
    <button type="button" class="composer-menu-toggle voice-ptt ${pttOn ? "active" : ""}" data-action="voice-push-to-talk" role="switch" aria-checked="${pttOn ? "true" : "false"}">
      <span class="mi-main"><span>${pttTitle}</span><span class="mi-sub">${pttSub}</span></span>
      <span class="mi-switch"><span class="mi-switch-knob"></span></span>
    </button>
    <button type="button" class="composer-menu-toggle tts-auto ${botTts ? "active" : ""}" data-action="bot-tts-toggle" data-bot-id="${escAttr(bot.id)}" role="switch" aria-checked="${botTts ? "true" : "false"}" ${!ttsOn ? "disabled" : ""}>
      <span class="mi-main"><span>🔊 Spoken summaries</span><span class="mi-sub">${ttsOn ? `High-level summary for ${esc(bot.display_name || bot.name)} (including background) · Voice: ${esc(bot.tts_voice || ttsDefaultVoice())}` : "Phonon TTS is not enabled on the server"}</span></span>
      <span class="mi-switch"><span class="mi-switch-knob"></span></span>
    </button>
    <button type="button" class="composer-menu-item" data-action="open-bot-voice-settings" data-bot-id="${escAttr(bot.id)}">
      <span class="mi-icon">🗣</span><span class="mi-text"><span class="mi-title">Bot voice: <strong id="composer-bot-voice-label">${esc(bot.tts_voice || "default")}</strong></span><span class="mi-sub">Choose or preview voice in Bot settings…</span></span>
    </button>
    <button type="button" class="composer-menu-item" data-action="open-tts-pronunciations">
      <span class="mi-icon">📖</span><span class="mi-text"><span class="mi-title">Pronunciation guide…</span><span class="mi-sub">Global TTS phonetic replacements (doctl, domains…)</span></span>
    </button>`;
}

function updateInputSettingsButton() {
  const bot = selectedBot();
  const btn = $("#composer-settings-btn");
  if (btn) btn.classList.toggle("has-active", composerSettingsActive(bot));
}

function updateComposerSettingsMenu() {
  const bot = selectedBot();
  const menu = $("#composer-settings-menu");
  if (menu && bot) {
    menu.innerHTML = renderComposerSettingsMenu(bot);
    updateInputSettingsButton();
  }
}

// ---------------------------------------------------------------------------
// 4. Timeline: activity strips, messages, interviews
// ---------------------------------------------------------------------------

function isStepMessage(m) {
  if (m.event_type === "interview_prompt") return false;
  if (m.event_type === "secret_prompt" || m.event_type === "user_alert" || m.event_type === "alert_dismissed") return false;
  if (m.role === "tool" && m.event_type === "tool_result") return true;
  if (m.role === "assistant" && (m.tool_calls || []).length > 0) return true;
  return false;
}

function buildTimelineItems(thread, opts = {}) {
  const items = [];
  const msgs = thread.messages || [];
  let pendingSteps = [];
  const flushStandalone = () => {
    if (pendingSteps.length) {
      items.push({ kind: "activity", key: pendingSteps[0].msg.seq, steps: pendingSteps });
      pendingSteps = [];
    }
  };
  for (const m of msgs) {
    if (m.event_type === "alert_dismissed") continue;
    if (isStepMessage(m)) {
      pendingSteps.push({ msg: m });
      continue;
    }
    if (m.role === "assistant" && m.event_type !== "interview_prompt" && m.event_type !== "secret_prompt" && m.event_type !== "user_alert") {
      items.push({ kind: "assistant_turn", key: m.seq, msg: m, steps: pendingSteps });
      pendingSteps = [];
      continue;
    }
    flushStandalone();
    items.push({ kind: "message", key: m.seq, msg: m });
  }
  let trailingSteps = [];
  if (pendingSteps.length) {
    if (opts.attachTrailingToStream) {
      trailingSteps = pendingSteps;
      pendingSteps = [];
    } else {
      flushStandalone();
    }
  }
  for (const c of thread.checkpoints || []) items.push({ kind: "checkpoint", key: c.covered_through_seq + 0.5, cp: c });
  items.sort((a, b) => a.key - b.key);
  return { items, trailingSteps };
}

function stepToolLabels(msg) {
  if (msg.role === "assistant") {
    const out = [];
    for (const tc of msg.tool_calls || []) out.push((tc.function && tc.function.name) || "tool");
    return out;
  }
  return [];
}

// Combine reasoning_content across all intermediate tool-calling steps of a
// turn plus the trailing/live reasoning so `Thought` never vanishes between
// tool calls and settled multi-step turns retain their full chain of thought.
function collectTurnThoughts(steps, tailReasoning = "") {
  const parts = [];
  for (const s of steps || []) {
    const r = s && s.msg && s.msg.role === "assistant" ? String(s.msg.reasoning_content || "").trim() : "";
    if (r) parts.push(r);
  }
  const tail = String(tailReasoning || "").trim();
  if (tail) parts.push(tail);
  return parts.join("\n\n");
}

function combinePriorAndLiveThoughts(priorText, liveText) {
  const prior = String(priorText || "").trim();
  const live = String(liveText || "").trim();
  if (prior && live) return prior + "\n\n" + live;
  return prior || live;
}

// Detect failed tool calls from their persisted tool_result content:
//   1) Go tool / argument errors ("error: ...") from Engine.executeTool
//   2) Non-zero bash command exit codes ("exit_code: <non-zero>\n...")
function detectToolFailure(toolName, resultText) {
  const raw = String(resultText ?? "");
  if (!raw) return null;
  if (raw.startsWith("error: ")) {
    const detail = raw.slice(7).trim() || "Tool call failed";
    const firstLine = detail.split(/\r?\n/).find((l) => l.trim() !== "") || detail;
    return {
      kind: "error",
      badge: "failed",
      headline: firstLine.trim(),
      detail,
    };
  }
  if (toolName === "bash") {
    const m = /^exit_code:\s*(-?\d+)(?:\r?\n|$)/.exec(raw);
    if (m) {
      const code = parseInt(m[1], 10);
      if (Number.isFinite(code) && code !== 0) {
        const rest = raw.slice(m[0].length).trim();
        const lines = rest
          ? rest
              .split(/\r?\n/)
              .map((l) => l.trim())
              .filter(Boolean)
          : [];
        const errLine =
          lines.find((l) => /\b(error|fatal|failed|denied|not found|invalid|exception|panic|refused|cannot|unable)\b/i.test(l)) ||
          lines[lines.length - 1] ||
          `Command exited with code ${code}`;
        return {
          kind: "exit",
          exitCode: code,
          badge: `exit ${code}`,
          headline: errLine,
          detail: rest || `exit_code: ${code}`,
        };
      }
    }
  }
  return null;
}

function renderTurnFailures(failedEntries, botId, turnKey) {
  if (!failedEntries || !failedEntries.length) return "";
  const allResolved = failedEntries.every((e) => e.resolved);
  const cards = failedEntries
    .map((e) => {
      const f = e.failure;
      const failKey = `tf:${botId || "bot"}:${turnKey}:${e.id || e.index}`;
      const open = state.openToolFailures.has(failKey);
      if (e.resolved) {
        const toolLabel = e.toolName ? `${toolIcon(e.toolName)} ${e.toolName}` : "↩ tool";
        const noteText = e.resolution || "";
        const fallbackSummary = !noteText && e.summary && e.summary !== e.toolName ? e.summary : "";
        return `
        <div class="tool-fail-card resolved ${open ? "open" : ""}" data-fail-key="${escAttr(failKey)}">
          <button type="button" class="tool-fail-head tool-fail-resolved-head" data-action="toggle-tool-fail" data-key="${escAttr(failKey)}" aria-expanded="${open ? "true" : "false"}">
            <span class="tool-fail-badge resolved">✓ Resolved</span>
            <span class="tool-fail-resolved-tool mono">${esc(toolLabel)}</span>
            ${noteText ? `<span class="tool-fail-resolution" title="${escAttr(noteText)}">— ${esc(noteText)}</span>` : fallbackSummary ? `<span class="tool-fail-resolution faint mono">${esc(fallbackSummary)}</span>` : ""}
            <span class="tool-fail-chev" aria-hidden="true">${open ? "▾" : "▸"}</span>
          </button>
          ${
            open
              ? `<div class="tool-fail-detail resolved">
                  ${noteText ? `<div class="activity-step-subhead">Resolution</div><div class="tool-fail-pre resolved-note">${esc(noteText)}</div>` : ""}
                  ${e.argsText ? `<div class="activity-step-subhead">Args</div><div class="tool-fail-pre mono">${esc(e.argsText)}</div>` : ""}
                  <div class="activity-step-subhead">Original Output${f && f.badge ? ` (${esc(f.badge)})` : ""}</div>
                  <div class="tool-fail-pre mono">${esc(e.resultText || (f && f.detail) || (f && f.headline) || "")}</div>
                </div>`
              : ""
          }
        </div>`;
      }
      const hasMore = Boolean(e.argsText || (f.detail && f.detail !== f.headline));
      const label = e.summary ? `${toolIcon(e.toolName)} ${e.summary}` : "↩ Tool error";
      return `
        <div class="tool-fail-card ${open ? "open" : ""}" data-fail-key="${escAttr(failKey)}">
          <div class="tool-fail-head">
            <span class="tool-fail-badge">✕ ${esc(f.badge)}</span>
            <span class="tool-fail-tool mono">${esc(label)}</span>
            ${hasMore ? `<button type="button" class="tool-fail-toggle" data-action="toggle-tool-fail" data-key="${escAttr(failKey)}" aria-expanded="${open ? "true" : "false"}">${open ? "▾ Hide" : "▸ Output"}</button>` : ""}
          </div>
          <div class="tool-fail-headline mono">${esc(f.headline)}</div>
          ${
            open
              ? `<div class="tool-fail-detail">
                  ${e.argsText ? `<div class="activity-step-subhead">Args</div><div class="tool-fail-pre mono">${esc(e.argsText)}</div>` : ""}
                  <div class="activity-step-subhead">Output</div>
                  <div class="tool-fail-pre mono">${esc(e.resultText || f.detail)}</div>
                </div>`
              : ""
          }
        </div>`;
    })
    .join("");
  return `<div class="turn-failures" role="log" aria-label="${allResolved ? "Resolved tool errors" : "Failed tool calls"}">${cards}</div>`;
}

// Renders a single compact one-line turn header combining datetime, Thinking
// expander, and Steps expander (plus collapsible drawers, inline failed-tool
// logs, and a calm non-jittering live progress box while the bot is working).
// CRITICAL: Chip slot order is strictly invariant — Thought/Thinking is ALWAYS
// before Steps so chips never swap positions across thinking <-> running_tool.
function renderTurnHeaderAndDrawers(cfg) {
  const steps = cfg.steps || [];
  const hasSteps = steps.length > 0;
  const actKey = hasSteps ? "act-" + steps[0].msg.seq : "";
  const stepsOpen = hasSteps && state.openGroups.has(actKey);
  const drawersTall = Boolean(state.tallDrawers);
  const pairOpts = { inFlight: Boolean(cfg.inFlight), interviewByCallId: cfg.interviewByCallId || null };
  const entries = hasSteps ? buildPairedSteps(steps, pairOpts) : [];
  const toolEntries = entries.filter((e) => e.kind === "tool");
  const count = toolEntries.length > 0 ? toolEntries.length : entries.length;
  const unresolvedFailedEntries = entries.filter((e) => e.status === "failed" && e.failure);
  const failedEntries = entries.filter((e) => (e.status === "failed" || e.status === "resolved") && e.failure);
  const failedCount = unresolvedFailedEntries.length;
  const toolKinds = hasSteps ? [...new Set(steps.flatMap((s) => stepToolLabels(s.msg)).filter(Boolean))] : [];
  const toolSummaryText = toolKinds.join(" · ");

  const priorThoughtText = collectTurnThoughts(steps, "");
  const thoughtText = collectTurnThoughts(steps, cfg.thoughtText || "");
  const hasThought = Boolean(thoughtText);
  const thoughtKey = cfg.thoughtKey || (hasSteps ? "th-act-" + steps[0].msg.seq : "");
  const thoughtOpen = Boolean(thoughtKey) && hasThought && state.openThoughts.has(thoughtKey);
  const thoughtActiveNow = Boolean(cfg.inFlight && !cfg.hasContent && (cfg.botState === "thinking" || cfg.thoughtStreaming));
  const stepsRunningNow = Boolean(cfg.inFlight && (cfg.botState === "running_tool" || toolEntries.some((e) => e.status === "running")));

  const whenText = cfg.createdAt ? fmtShortWhen(cfg.createdAt) : "";
  const whenTitle = cfg.createdAt ? fmtDate(cfg.createdAt) : "";
  const subtleOnly = Boolean(whenText) && !hasThought && !hasSteps && !cfg.inFlight;

  const chips = [];
  if (whenText) {
    chips.push(`<span class="turn-time" title="${escAttr(whenTitle)}">${esc(whenText)}</span>`);
  }
  // Slot 1: ALWAYS Thought / Thinking (never placed after Steps).
  if (hasThought) {
    chips.push(
      `<button type="button" class="turn-chip thought ${thoughtOpen ? "open" : ""} ${thoughtActiveNow ? "streaming" : ""}" data-action="toggle-thought" data-key="${escAttr(thoughtKey)}"><span class="turn-chev">${thoughtOpen ? "▾" : "▸"}</span><span class="thought-chip-label">${thoughtActiveNow ? "Thinking…" : "Thought"}</span></button>`
    );
  } else if (cfg.inFlight && !cfg.hasContent) {
    const compacting = cfg.botState === "compacting";
    chips.push(
      `<span class="turn-chip thought streaming${compacting ? " compacting" : ""}" id="stream-thought-chip" aria-live="polite"><span>${compacting ? "Compacting…" : "Thinking…"}</span></span>`
    );
  }
  // Slot 2: ALWAYS Steps (never jumps left of Thought).
  if (hasSteps) {
    chips.push(
      `<button type="button" class="turn-chip steps ${stepsOpen ? "open" : ""} ${stepsRunningNow ? "in-flight" : ""} ${failedCount > 0 ? "has-failures" : ""}" data-action="toggle-activity" data-key="${escAttr(actKey)}"><span class="turn-chev">${stepsOpen ? "▾" : "▸"}</span><span class="steps-count">${count} step${count === 1 ? "" : "s"}</span>${failedCount > 0 ? `<span class="steps-failed-pill">✕ ${failedCount} failed</span>` : ""}${toolSummaryText ? `<span class="steps-tools">${esc(toolSummaryText)}</span>` : ""}</button>`
    );
  }
  if (thoughtOpen || stepsOpen) {
    chips.push(
      `<button type="button" class="turn-tall-btn ${drawersTall ? "active" : ""}" data-action="toggle-activity-tall" aria-pressed="${drawersTall ? "true" : "false"}" title="${drawersTall ? "Normal height (applies to all turns)" : "Full height (applies to all turns)"}">${drawersTall ? "⊟" : "⊞"}</button>`
    );
  }
  if (!chips.length && cfg.streaming) {
    chips.push(`<span class="turn-time streaming-label">Responding…</span>`);
  }

  const bar = chips.length ? `<div class="turn-bar ${subtleOnly ? "time-only" : ""}">${chips.join("")}</div>` : "";
  let drawers = "";
  if (thoughtOpen) {
    const idAttr = cfg.streamThought ? ` id="stream-reasoning"` : "";
    drawers += `<div class="turn-drawer thought ${drawersTall ? "tall" : ""}"${idAttr} data-thought-key="${escAttr(thoughtKey)}" data-prior-thoughts="${escAttr(priorThoughtText)}">${esc(thoughtText)}</div>`;
  }
  if (stepsOpen) {
    drawers += `<div class="turn-drawer steps activity-strip ${stepsRunningNow ? "in-flight" : ""} ${drawersTall ? "tall" : ""}"><div class="activity-strip-body" data-strip-key="${escAttr(actKey)}" data-in-flight="${cfg.inFlight ? "1" : "0"}">${renderActivityStepDetails(steps, entries)}</div></div>`;
  }

  const turnKey = cfg.turnKey || actKey || thoughtKey || "turn";
  const failures = renderTurnFailures(failedEntries, cfg.botId || "bot", turnKey);

  // Calm live progress window shown while the bot is thinking or executing tools
  // before streaming final prose, so the user sees live thoughts and active tool
  // commands without having to expand a drawer first.
  let liveBox = "";
  if (cfg.inFlight && !cfg.hasContent && !thoughtOpen) {
    let runningEntry = null;
    for (let i = toolEntries.length - 1; i >= 0; i--) {
      if (toolEntries[i].status === "running") {
        runningEntry = toolEntries[i];
        break;
      }
    }
    let statusRow = "";
    if (runningEntry) {
      statusRow = `<button type="button" class="turn-live-status running" data-action="toggle-activity" data-key="${escAttr(actKey)}" title="Click to inspect tool steps"><span class="turn-live-dot"></span><span class="turn-live-verb">Running</span><span class="turn-live-cmd mono">${esc(toolIcon(runningEntry.toolName) + " " + runningEntry.summary)}</span></button>`;
    } else if (cfg.botState === "running_tool" && cfg.currentActivity) {
      statusRow = `<div class="turn-live-status running"><span class="turn-live-dot"></span><span class="turn-live-verb">Running</span><span class="turn-live-cmd mono">${esc(toolIcon(cfg.currentActivity) + " " + cfg.currentActivity)}</span></div>`;
    } else if (cfg.botState === "compacting") {
      statusRow = `<div class="turn-live-status compacting"><span class="turn-live-dot"></span><span class="turn-live-verb">Compacting</span><span class="turn-live-cmd mono">conversation…</span></div>`;
    }
    // While the bot is only thinking, the turn bar's chip already says so and the
    // box carries just the live thought text (omitted until there is some). While
    // compacting, the box carries a "Compacting conversation…" status row so the
    // in-progress indicator has a distinct detail beyond the short chip label.
    if (statusRow || hasThought) {
      liveBox = `
      <div class="turn-live-box${cfg.botState === "compacting" ? " compacting" : ""}" id="turn-live-box">
        ${statusRow}
        <div class="turn-live-thought mono" id="stream-thought-live" data-prior-thoughts="${escAttr(priorThoughtText)}" ${hasThought ? "" : "hidden"}>${esc(thoughtText)}</div>
      </div>`;
    }
  }

  return `${bar}${drawers}${failures}${liveBox}`;
}

function renderActivityStrip(steps, opts = {}) {
  const lastStep = steps[steps.length - 1];
  const createdAt = !opts.inFlight && lastStep && lastStep.msg ? lastStep.msg.created_at : "";
  const firstSeq = steps[0] && steps[0].msg ? steps[0].msg.seq : "act";
  return `<div class="msg assistant activity-only">${renderTurnHeaderAndDrawers({
    steps,
    botId: opts.botId || "",
    turnKey: "act-" + firstSeq,
    inFlight: opts.inFlight,
    botState: opts.botState || "",
    currentActivity: opts.currentActivity || "",
    createdAt,
    interviewByCallId: opts.interviewByCallId,
  })}</div>`;
}

function toolIcon(name) {
  const n = name || "";
  if (n === "request_secret_file" || n === "request_secret_env") return "🔐";
  if (n === "flag_alert") return "🚨";
  if (n === "resolve_tool_error") return "✓";
  if (n === "bash") return "⚙️";
  if (n === "show_file") return "📂";
  if (/read/.test(n)) return "📄";
  if (/write|edit/.test(n)) return "✏️";
  if (/search/.test(n)) return "🔎";
  if (/fetch|web/.test(n)) return "🌐";
  if (/question|interview/.test(n)) return "💬";
  return "🔧";
}

// A concise one-line preview for a tool call (e.g. "bash — python3 check.py").
function toolSummary(name, args) {
  let a = {};
  try {
    a = JSON.parse(args || "{}") || {};
  } catch {
    a = {};
  }
  const n = name || "tool";
  const first = (v) => (typeof v === "string" ? v : Array.isArray(v) && v.length ? v[0] : "");
  switch (n) {
    case "bash":
      return a.command ? `bash — ${String(a.command).slice(0, 60)}` : "bash";
    case "write_file":
    case "write":
      return a.path || a.file_path ? `write_file — ${String(a.path || a.file_path).slice(0, 60)}` : "write_file";
    case "edit_file":
    case "edit":
      return a.path || a.file_path ? `edit_file — ${String(a.path || a.file_path).slice(0, 60)}` : "edit_file";
    case "read_file":
    case "read":
      return a.path || a.file_path ? `read_file — ${String(a.path || a.file_path).slice(0, 60)}` : "read_file";
    case "web_search":
    case "search": {
      const q = first(a.queries) || first(a.query) || a.query;
      return q ? `web_search — "${String(q).slice(0, 60)}"` : "web_search";
    }
    case "web_fetch":
    case "fetch":
      return a.url ? `web_fetch — ${String(a.url).slice(0, 60)}` : "web_fetch";
    case "ask_questions":
    case "interview":
      return "ask_questions — interview prompt";
    case "show_file": {
      const t = splitShowFilePathTarget(
        a.path || a.file_path || "",
        a.start_line || a.line || 0,
        a.end_line || 0,
        a.anchor || ""
      );
      const line = t.startLine ? `:${t.startLine}${t.endLine > t.startLine ? `-${t.endLine}` : ""}` : "";
      const frag = t.anchor ? `#${t.anchor}` : "";
      return t.path ? `show_file — ${t.path}${line}${frag}` : "show_file";
    }
    case "request_secret_file":
      return `request_secret_file — ${String(a.name || "secret").slice(0, 32)} → ${String(a.path || "").slice(0, 40)}`;
    case "request_secret_env":
      return `request_secret_env — ${String(a.var_name || a.name || "VAR").slice(0, 32)} in ${String(a.path || ".env").slice(0, 40)}`;
    case "flag_alert":
      return a.title ? `flag_alert — ${String(a.title).slice(0, 56)}` : "flag_alert";
    case "resolve_tool_error":
      return a.resolution
        ? `resolve_tool_error — ${String(a.resolution).slice(0, 60)}`
        : a.tool_call_id
          ? `resolve_tool_error — ${String(a.tool_call_id).slice(0, 40)}`
          : "resolve_tool_error";
    default: {
      const val = Object.values(a).find((v) => typeof v === "string" && v !== "");
      return val ? `${n} — ${String(val).slice(0, 60)}` : n;
    }
  }
}

// Pair assistant tool_calls with their tool_result messages into numbered steps.
function buildPairedSteps(steps, opts = {}) {
  const inFlight = Boolean(opts.inFlight);
  const interviewByCallId = opts.interviewByCallId || null;
  const resultMap = new Map();
  for (const s of steps) {
    const m = s.msg;
    if (m.role === "tool" && m.tool_call_id) resultMap.set(m.tool_call_id, m);
  }
  const entries = [];
  const consumed = new Set();
  let idx = 0;
  for (const s of steps) {
    const m = s.msg;
    if (m.role === "assistant") {
      if (m.reasoning_content) {
        entries.push({ index: ++idx, kind: "thought", text: m.reasoning_content });
      }
      for (const tc of m.tool_calls || []) {
        const id = tc.id || tc.tool_call_id;
        const name = (tc.function && tc.function.name) || tc.type || "tool";
        const argsText = prettyArgs(tc.function && tc.function.arguments);
        let rawArgs = {};
        try {
          rawArgs = JSON.parse((tc.function && tc.function.arguments) || "{}") || {};
        } catch {
          rawArgs = {};
        }
        const resultMsg = id != null && resultMap.has(id) ? resultMap.get(id) : null;
        const hasResult = resultMsg != null;
        const iv = !hasResult && id != null && interviewByCallId ? interviewByCallId.get(id) : null;
        if (id != null) consumed.add(id);
        let status = "done";
        let resultText = hasResult ? String(resultMsg.content ?? "") : "";
        const resolved = Boolean(hasResult && resultMsg.tool_error_resolved);
        const resolution = hasResult && resultMsg.tool_error_resolution ? String(resultMsg.tool_error_resolution).trim() : "";
        let pending = false;
        let failure = null;
        if (hasResult) {
          failure = detectToolFailure(name, resultText);
          if (!failure && resolved) {
            const firstLine = resultText.split(/\r?\n/).find((l) => l.trim() !== "") || "Tool error";
            failure = {
              kind: "error",
              badge: "error",
              headline: firstLine.trim(),
              detail: resultText || firstLine.trim(),
            };
          }
          status = failure ? (resolved ? "resolved" : "failed") : "done";
        } else if (iv) {
          if (iv.status === "awaiting") {
            status = "awaiting";
          } else {
            status = "done";
            resultText = iv.resultText || "";
          }
        } else if ((name === "ask_questions" || name === "interview" || name === "request_secret_file" || name === "request_secret_env" || name === "flag_alert") && !inFlight) {
          status = "done";
        } else if (inFlight) {
          status = "running";
          pending = true;
        } else {
          status = "stopped";
        }
        const entry = {
          index: ++idx,
          kind: "tool",
          id,
          toolName: name,
          argsText,
          summary: toolSummary(name, tc.function && tc.function.arguments),
          resultText,
          pending,
          status,
          failure,
          resolved,
          resolution,
        };
        if (name === "show_file") {
          const t = splitShowFilePathTarget(
            rawArgs.path || rawArgs.file_path || "",
            rawArgs.start_line || rawArgs.line || 0,
            rawArgs.end_line || 0,
            rawArgs.anchor || ""
          );
          entry.path = t.path;
          entry.startLine = t.startLine;
          entry.endLine = t.endLine;
          entry.anchor = t.anchor;
        }
        entries.push(entry);
      }
    } else if (m.role === "tool") {
      if (m.tool_call_id && consumed.has(m.tool_call_id)) continue; // already paired
      const resolved = Boolean(m.tool_error_resolved);
      const resolution = m.tool_error_resolution ? String(m.tool_error_resolution).trim() : "";
      let failure = detectToolFailure("", m.content);
      if (!failure && resolved) {
        const raw = String(m.content ?? "");
        const firstLine = raw.split(/\r?\n/).find((l) => l.trim() !== "") || "Tool error";
        failure = {
          kind: "error",
          badge: "error",
          headline: firstLine.trim(),
          detail: raw || firstLine.trim(),
        };
      }
      entries.push({
        index: ++idx,
        kind: "orphan",
        id: m.tool_call_id || `seq-${m.seq}`,
        text: m.content,
        resultText: m.content,
        toolCallId: m.tool_call_id,
        status: failure ? (resolved ? "resolved" : "failed") : "done",
        failure,
        resolved,
        resolution,
      });
    }
  }
  return entries;
}

function renderPairedStepHeader(e) {
  if (e.kind === "thought") return `<div class="activity-step-head thought">💭 Thought</div>`;
  if (e.kind === "orphan") {
    const st =
      e.status === "failed"
        ? `<span class="step-status failed">✕ ${esc((e.failure && e.failure.badge) || "failed")}</span>`
        : e.status === "resolved"
          ? `<span class="step-status resolved">✓ resolved</span>`
          : "";
    return `<div class="activity-step-head">↩ Tool result${st}</div>`;
  }
  let status;
  if (e.status === "running" || (e.status === undefined && e.pending)) {
    status = `<span class="step-status running">⏳ running…</span>`;
  } else if (e.status === "awaiting") {
    status = `<span class="step-status awaiting">💬 awaiting answer</span>`;
  } else if (e.status === "stopped") {
    status = `<span class="step-status stopped">— stopped</span>`;
  } else if (e.status === "failed") {
    status = `<span class="step-status failed">✕ ${esc((e.failure && e.failure.badge) || "failed")}</span>`;
  } else if (e.status === "resolved") {
    status = `<span class="step-status resolved">✓ resolved</span>`;
  } else {
    status = `<span class="step-status done">✓</span>`;
  }
  let openBtn = "";
  if (e.toolName === "show_file" && e.path) {
    openBtn = `<button type="button" class="btn small ghost step-open" data-action="ws-open-target" data-path="${escAttr(e.path)}" data-start-line="${e.startLine || 0}" data-end-line="${e.endLine || 0}" data-anchor="${escAttr(e.anchor || "")}" title="Open in File Viewer">Open</button>`;
  }
  return `<div class="activity-step-head">#${e.index} ${esc(toolIcon(e.toolName) + " " + e.summary)}${openBtn}${status}</div>`;
}

function renderPairedStepBody(e) {
  if (e.kind === "thought") return `<div class="activity-step-body">${esc(e.text)}</div>`;
  if (e.kind === "orphan") return `<div class="activity-step-body mono ${e.status === "failed" ? "failed" : ""}">${esc(e.text)}</div>`;
  let html = "";
  if (e.resolved && e.resolution) html += `<div class="activity-step-subhead">Resolution</div><div class="activity-step-body">${esc(e.resolution)}</div>`;
  if (e.argsText) html += `<div class="activity-step-subhead">Args</div><div class="activity-step-body mono">${esc(e.argsText)}</div>`;
  if (e.pending) html += `<div class="activity-step-body pending">…</div>`;
  else if (e.resultText) html += `<div class="activity-step-subhead">Result</div><div class="activity-step-body mono result ${e.status === "failed" ? "failed" : ""}">${esc(e.resultText)}</div>`;
  return html;
}

function renderActivityStepDetails(steps, prebuiltEntries) {
  const entries = prebuiltEntries || buildPairedSteps(steps);
  return entries
    .map(
      (e) => `
    <div class="activity-step ${e.pending ? "pending" : ""} ${e.status === "failed" ? "failed" : ""} ${e.status === "resolved" ? "resolved" : ""}">
      ${renderPairedStepHeader(e)}
      ${renderPairedStepBody(e)}
    </div>`
    )
    .join("");
}

function eventBadge(m, pod) {
  const ev = m.event_type;
  if (ev === "bot_message") {
    const cross = m.sender_pod_slug && m.sender_pod_slug !== (pod && pod.slug);
    return cross
      ? { cls: "cross", badge: `<span class="event-badge cross">From privileged pod: ${esc(m.sender || "?")}@${esc(m.sender_pod_slug)}</span>` }
      : { cls: "bot", badge: `<span class="event-badge bot">From bot: ${esc(m.sender || "?")}</span>` };
  }
  if (ev === "webhook_event") return { cls: "webhook", badge: `<span class="event-badge webhook">Webhook: ${esc(m.sender || "inbound")}</span>` };
  if (ev === "process_event") return { cls: "proc", badge: `<span class="event-badge proc">Process Exited</span>` };
  if (ev === "timer_event") return { cls: "timer", badge: `<span class="event-badge timer">Timer</span>` };
  if (ev === "error_notice") return { cls: "error", badge: `<span class="event-badge error">Error</span>` };
  if (ev === "system_notice") return { cls: "system", badge: `<span class="event-badge system">System</span>` };
  if (ev === "secret_response") {
    const declined = /declined/i.test(m.content || "");
    return { cls: "secret-response", badge: `<span class="event-badge secret">${declined ? "🔐 Secret declined" : "🔐 Secret saved"}</span>` };
  }
  return { cls: "system", badge: `<span class="event-badge system">${esc(m.sender || m.event_type || "")}</span>` };
}

function renderUserMessage(m) {
  const body = renderMarkdown(unwrapEventContent(m.content));
  const when = fmtShortWhen(m.created_at);
  return `
    <div class="msg user" id="msg-${m.seq}" data-created-at="${escAttr(m.created_at || "")}">
      <div class="user-bubble">${body}</div>
      ${when ? `<div class="msg-meta user-meta" title="${escAttr(fmtDate(m.created_at))}">${esc(when)}</div>` : ""}
    </div>`;
}

function renderAssistantTurn(m, steps = [], botId = "", opts = {}) {
  const head = renderTurnHeaderAndDrawers({
    steps,
    botId,
    turnKey: "msg-" + m.seq,
    thoughtText: m.reasoning_content || "",
    thoughtKey: "th-" + m.seq,
    createdAt: m.created_at,
    interviewByCallId: opts.interviewByCallId,
  });
  return `
    <div class="msg assistant final" id="msg-${m.seq}">
      ${head}
      <div class="msg-content">${renderMarkdown(m.content)}</div>
    </div>`;
}

function resolveSenderBotForMessage(m, currentPod) {
  const senderSlug = String(m.sender || extractEventAttr(m.content, "from") || "bot").trim() || "bot";
  const fromPodSlug = String(m.sender_pod_slug || extractEventAttr(m.content, "from_pod") || "").trim();
  const isCrossPod = Boolean(
    (m.sender_pod_id && currentPod && m.sender_pod_id !== currentPod.id) ||
      (fromPodSlug && currentPod && currentPod.slug && fromPodSlug !== currentPod.slug)
  );
  let senderPod = null;
  if (m.sender_pod_id) {
    senderPod = (state.pods || []).find((p) => p.id === m.sender_pod_id) || null;
  }
  if (!senderPod && fromPodSlug) {
    senderPod = (state.pods || []).find((p) => p.slug === fromPodSlug) || null;
  }
  if (!senderPod && !isCrossPod) {
    senderPod = currentPod || null;
  }
  let senderBot = senderPod ? (senderPod.bots || []).find((b) => b.name === senderSlug) || null : null;
  if (!senderBot && !isCrossPod && currentPod) {
    senderBot = (currentPod.bots || []).find((b) => b.name === senderSlug) || null;
  }
  const displayName = senderBot ? senderBot.display_name || senderBot.name : senderSlug;
  const showSlug = senderBot && senderBot.display_name && senderBot.display_name !== senderBot.name ? senderBot.name : "";
  const headId = normalizeAvatarHead(senderBot && senderBot.avatar_head);
  const senderPodLocked = Boolean(senderPod && isPodLocked(senderPod));
  const avatarConfig = !senderPodLocked && senderBot ? senderBot.avatar_config || "" : "";
  const podLabel = isCrossPod ? ((senderPod && (senderPod.display_name || senderPod.slug)) || fromPodSlug || "other pod") : "";
  const privileged = extractEventAttr(m.content, "privileged") === "true";
  return {
    senderBot,
    senderSlug,
    displayName,
    showSlug,
    headId,
    avatarConfig,
    isCrossPod,
    podLabel,
    privileged,
  };
}

function renderBotToBotMessage(m, pod) {
  const info = resolveSenderBotForMessage(m, pod);
  const avatarSrc = getStaticAvatarDataURL(info.headId, info.avatarConfig || null);
  const body = renderMarkdown(unwrapEventContent(m.content));
  const when = fmtShortWhen(m.created_at);
  const tagText = info.isCrossPod
    ? info.privileged
      ? `From privileged pod · ${info.podLabel}`
      : `From pod · ${info.podLabel}`
    : "From bot";
  const avatarImg = avatarSrc
    ? `<img class="bot-msg-avatar ${info.headId === "cyber" ? "is-pixelated" : ""}" src="${escAttr(avatarSrc)}" alt="${escAttr(info.displayName)} avatar" width="28" height="28" data-head-id="${escAttr(info.headId)}" data-avatar-config="${escAttr(info.avatarConfig)}" />`
    : `<span class="bot-msg-avatar-fallback" aria-hidden="true">${esc(info.displayName.slice(0, 1).toUpperCase())}</span>`;
  const whoInner = `
    <span class="bot-msg-avatar-wrap">${avatarImg}</span>
    <span class="bot-inbound-name">${esc(info.displayName)}</span>
    ${info.showSlug ? `<span class="bot-inbound-slug">@${esc(info.showSlug)}</span>` : ""}`;
  const whoHtml = info.senderBot
    ? `<button type="button" class="bot-inbound-who is-clickable" data-action="select-bot" data-bot-id="${escAttr(info.senderBot.id)}" title="${escAttr(`Open ${info.displayName}'s chat`)}">${whoInner}</button>`
    : `<div class="bot-inbound-who">${whoInner}</div>`;
  return `
    <div class="msg bot-inbound ${info.isCrossPod ? "is-cross-pod" : ""}" id="msg-${m.seq}" data-sender-bot-id="${escAttr(info.senderBot ? info.senderBot.id : "")}">
      <div class="bot-inbound-card">
        <div class="bot-inbound-head">
          ${whoHtml}
          <span class="bot-inbound-tag ${info.isCrossPod ? "cross" : ""}">${esc(tagText)}</span>
          ${when ? `<span class="bot-inbound-when" title="${escAttr(fmtDate(m.created_at))}">${esc(when)}</span>` : ""}
        </div>
        ${body ? `<div class="bot-inbound-body msg-content">${body}</div>` : ""}
      </div>
    </div>`;
}

function renderEventMessage(m, pod) {
  const { cls, badge } = eventBadge(m, pod);
  const body = renderMarkdown(unwrapEventContent(m.content));
  const when = fmtShortWhen(m.created_at);
  return `
    <div class="msg event-card ${cls}" id="msg-${m.seq}">
      <div class="event-card-head">${badge}${when ? `<span title="${escAttr(fmtDate(m.created_at))}">${esc(when)}</span>` : ""}</div>
      ${body ? `<div class="event-card-body">${body}</div>` : ""}
    </div>`;
}

// --- task_event structured meta cards ---------------------------------------

const TASK_ACTION_META = {
  started: { label: "Started", cls: "started", icon: "▶" },
  completed: { label: "Completed", cls: "completed", icon: "✓" },
  closed: { label: "Closed", cls: "closed", icon: "■" },
  reopened: { label: "Reopened", cls: "reopened", icon: "↻" },
  titled: { label: "Renamed", cls: "titled", icon: "✎" },
};

function parseTaskEventPayload(m) {
  try {
    const p = JSON.parse(String(m && m.content) || "{}");
    if (p && typeof p === "object") return p;
  } catch {
    /* not JSON: treat as empty */
  }
  return {};
}

// Plain-text (no Markdown) rendering for compact meta cards: escape then keep
// newlines so long summaries stay legible without invoking the Markdown engine.
function renderCompactText(s) {
  return esc(String(s ?? "")).replace(/\n/g, "<br>");
}

function renderTaskEventMetaRows(p) {
  const rows = [];
  if (Array.isArray(p.cancelled_timers) && p.cancelled_timers.length) {
    rows.push(`<div class="task-event-meta"><span class="task-event-meta-label">Cancelled timers</span>${esc(p.cancelled_timers.join(", "))}</div>`);
  }
  if (Array.isArray(p.handed_over_procs) && p.handed_over_procs.length) {
    rows.push(`<div class="task-event-meta"><span class="task-event-meta-label">Handed-over procs</span>${esc(p.handed_over_procs.join(", "))}</div>`);
  }
  return rows.join("");
}

function renderTaskEventCard(m, pod, ctx = {}) {
  const p = parseTaskEventPayload(m);
  const action = String(p.action || "");
  const meta = TASK_ACTION_META[action] || { label: action || "Updated", cls: "updated", icon: "•" };
  const taskId = p.task_id || "";
  const task = taskId ? findBot(taskId) : null;
  const deleted = Boolean(taskId) && !task;
  const title = (task && taskTitle(task)) || p.task_title || taskId;
  const when = fmtShortWhen(m.created_at);
  const badge = `<span class="task-event-badge ${meta.cls}"><span aria-hidden="true">${meta.icon}</span> ${esc(meta.label)}</span>`;
  const titleHtml = `<span class="task-event-title">${esc(title)}</span>${deleted ? `<span class="task-event-deleted">(deleted)</span>` : ""}`;
  let details = "";
  if (p.summary) details += `<div class="task-event-summary">${renderCompactText(p.summary)}</div>`;
  // Show the complete deliverable inside the green completion card when it is
  // non-empty and differs (trimmed) from the summary, so the user sees it
  // cleanly without the parent repeating it. Escaped via renderCompactText.
  const summaryTrim = String(p.summary || "").trim();
  const outputTrim = String(p.output || "").trim();
  if (outputTrim && outputTrim !== summaryTrim) {
    details += `<details open class="task-event-output"><summary>Deliverable</summary><div class="task-event-output-body">${renderCompactText(outputTrim)}</div></details>`;
  }
  if (p.facts) details += `<div class="task-event-facts"><span class="task-event-facts-label">Facts</span>${renderCompactText(p.facts)}</div>`;
  details += renderTaskEventMetaRows(p);
  const whenHtml = when ? `<span class="task-event-when" title="${escAttr(fmtDate(m.created_at))}">${esc(when)}</span>` : "";
  if (deleted) {
    return `
    <div class="msg task-event-card ${meta.cls} is-deleted" id="msg-${m.seq}">
      <div class="task-event-head">${badge}${titleHtml}${whenHtml}</div>
      ${details}
    </div>`;
  }
  return `
    <div class="msg task-event-card ${meta.cls}" id="msg-${m.seq}">
      <div class="task-event-head" data-action="select-bot" data-bot-id="${escAttr(taskId)}" role="button" tabindex="0" aria-label="${escAttr("Open task")}" title="${escAttr("Open task")}">${badge}${titleHtml}${whenHtml}<span class="task-event-open" aria-hidden="true">Open task ›</span></div>
      ${details}
    </div>`;
}

// Bottom-of-thread summary card for a closed/completed task's OWN thread, so a
// `complete_task` that ends on a tool result still shows a clean summary with a
// Reopen button (there is no final assistant bubble for it).
function renderTaskBottomSummaryCard(bot, thread) {
  if (!bot || !isTaskBot(bot) || bot.task_status !== "closed") return "";
  let payload = null;
  const evMsgs = (thread.messages || []).filter((m) => m.event_type === "task_event");
  for (let i = evMsgs.length - 1; i >= 0; i--) {
    const p = parseTaskEventPayload(evMsgs[i]);
    if (p.action === "completed" || p.action === "closed") {
      payload = p;
      break;
    }
  }
  const result = String(bot.task_result || "").trim();
  if (!payload && !result) return "";
  const completed = Boolean(payload && payload.action === "completed");
  const badgeCls = completed ? "completed" : "closed";
  const badgeLabel = completed ? "✓ Completed" : "■ Closed";
  const summary = (payload && payload.summary) || result;
  let html = `<div class="task-completion-card">`;
  html += `<div class="task-completion-head"><span class="task-event-badge ${badgeCls}">${badgeLabel}</span><span class="task-completion-title">${esc(taskTitle(bot))}</span></div>`;
  if (summary) html += `<div class="task-completion-summary">${renderCompactText(summary)}</div>`;
  if (payload && payload.output) html += `<details class="task-completion-output"><summary>Task output</summary><div class="task-completion-output-body">${renderCompactText(payload.output)}</div></details>`;
  if (payload && payload.facts) html += `<div class="task-event-facts"><span class="task-event-facts-label">Facts</span>${renderCompactText(payload.facts)}</div>`;
  html += renderTaskEventMetaRows(payload || {});
  html += `<div class="task-completion-actions"><button type="button" class="btn small" data-action="task-reopen" data-task-id="${escAttr(bot.id)}">↻ Reopen</button></div>`;
  html += `</div>`;
  return html;
}

function renderMessage(m, pod, ctx = {}) {
  if (m.event_type === "secret_prompt") return renderSecretPrompt(m, pod, ctx);
  if (m.event_type === "secret_response") return renderEventMessage(m, pod);
  if (m.event_type === "user_alert") return renderUserAlert(m, pod, ctx);
  if (m.event_type === "alert_dismissed") return "";
  if (m.event_type === "task_event") return renderTaskEventCard(m, pod, ctx);
  if (m.event_type === "interview_prompt") return renderInterviewPrompt(m, pod, ctx);
  if (m.event_type === "interview_response") return renderInterviewResponse(m, pod);
  if (m.event_type === "bot_message") return renderBotToBotMessage(m, pod);
  if (
    m.event_type === "webhook_event" ||
    m.event_type === "process_event" ||
    m.event_type === "timer_event" ||
    m.event_type === "error_notice" ||
    m.event_type === "system_notice"
  ) {
    return renderEventMessage(m, pod);
  }
  if (m.role === "assistant") return renderAssistantTurn(m, []);
  if (m.event_type === "user_message" || m.role === "user") return renderUserMessage(m);
  return renderEventMessage(m, pod);
}

function renderCheckpoint(cp) {
  return `
    <div class="checkpoint">
      <button class="btn small ghost" data-action="toggle-checkpoint" data-checkpoint-id="${escAttr(cp.id)}">▸ Compaction checkpoint</button>
    </div>
    <div class="checkpoint-summary" id="cp-${escAttr(cp.id)}" hidden>${renderMarkdown(cp.summary_markdown)}</div>`;
}

// ---------------------------------------------------------------------------
// Progressive block-aware streaming renderer (paragraphs + GFM tables)
// ---------------------------------------------------------------------------

// === STREAMING-PARSER-BEGIN (pure, no DOM; unit-tested via /tmp) ===
function estimateTableCols(headerLine) {
  let s = String(headerLine ?? "").trim();
  if (s.startsWith("|")) s = s.slice(1);
  if (s.endsWith("|")) s = s.slice(0, -1);
  s = s.trim();
  if (s === "" || s === "|") return 3;
  return Math.min(8, Math.max(2, s.split("|").length));
}

function isTableDelimiterRow(line) {
  const t = String(line ?? "").trim();
  if (!t.includes("|") || !t.includes("-")) return false;
  return /^\|?(?:\s*:?-+?:?\s*\|)+\s*(?::?-+?:?\s*)?$/.test(t);
}

function isTableDelimiterPrefix(line) {
  const t = String(line ?? "").trim();
  if (t === "") return true;
  return /^\|[\s:\-|]*$/.test(t) || /^\s*:?-+:?\s*\|[\s:\-|]*$/.test(t);
}

const TABLE_BLOCK_START = /^\s*(#{1,6}\s|```|~~~|>\s|[-*+]\s|\d+\.\s)/;

function scanStreamingTable(lines, headerIdx, cols, leadingPipe) {
  let j = headerIdx + 2;
  while (j < lines.length) {
    if (j === lines.length - 1 && lines[j] === "") {
      // Only the trailing newline of row j-1; the next row's pipe hasn't arrived.
      return { done: false };
    }
    if (lines[j].trim() === "" && j < lines.length - 1) {
      return { done: true, nextI: j + 1, markdown: lines.slice(headerIdx, j).join("\n") };
    }
    if (leadingPipe) {
      if (lines[j].trim() !== "" && !lines[j].trimStart().startsWith("|")) {
        return { done: true, nextI: j, markdown: lines.slice(headerIdx, j).join("\n") };
      }
    } else if (j < lines.length - 1 && (!lines[j].includes("|") || TABLE_BLOCK_START.test(lines[j]))) {
      return { done: true, nextI: j, markdown: lines.slice(headerIdx, j).join("\n") };
    }
    j++;
  }
  return { done: false };
}

function splitStreamingSegments(content) {
  const lines = String(content ?? "").split("\n");
  const segs = [];
  let textBuf = [];
  const flushText = () => {
    if (textBuf.length) {
      const text = textBuf.join("\n");
      if (text.trim() !== "") segs.push({ kind: "text", text });
      textBuf = [];
    }
  };

  let i = 0;
  let fence = null; // { ch: "`" | "~", len: number } while inside a code fence

  while (i < lines.length) {
    const line = lines[i];

    // Fenced code blocks: lines inside (```/~~~) are always plain text.
    const fm = /^\s*(```|~~~)/.exec(line);
    if (fm) {
      const ch = fm[1][0];
      const len = fm[1].length;
      if (fence === null) {
        fence = { ch, len };
        textBuf.push(line);
        i++;
        continue;
      } else if (ch === fence.ch && len >= fence.len) {
        fence = null;
        textBuf.push(line);
        i++;
        continue;
      }
    }
    if (fence !== null) {
      textBuf.push(line);
      i++;
      continue;
    }

    // Leading-pipe GFM table candidate.
    if (line.trimStart().startsWith("|")) {
      const cols = estimateTableCols(line);
      if (i === lines.length - 1) {
        // First `|...` header line still being typed: show the skeleton at once.
        flushText();
        segs.push({ kind: "table-loading", cols });
        i++;
        continue;
      }
      if (i + 1 === lines.length - 1) {
        // On line 2 of the candidate (no trailing newline after it yet).
        if (isTableDelimiterRow(lines[i + 1]) || isTableDelimiterPrefix(lines[i + 1])) {
          flushText();
          segs.push({ kind: "table-loading", cols });
          i += 2;
          continue;
        }
        // Line 2 has non-delimiter content: not a table after all.
        textBuf.push(line);
        i++;
        continue;
      }
      // Line 2 is terminated; only a confirmed delimiter row makes it a table.
      if (!isTableDelimiterRow(lines[i + 1])) {
        textBuf.push(line);
        i++;
        continue;
      }
      const res = scanStreamingTable(lines, i, cols, true);
      if (res.done) {
        flushText();
        segs.push({ kind: "table-done", markdown: res.markdown, cols });
        i = res.nextI;
        continue;
      }
      flushText();
      segs.push({ kind: "table-loading", cols });
      i = lines.length;
      continue;
    }

    // Non-leading-pipe GFM table candidate (e.g. `Col A | Col B`).
    const bare = line.replace(/`[^`]*`/g, "");
    if (!line.trimStart().startsWith("|") && bare.includes("|") && i + 1 < lines.length) {
      const next = lines[i + 1];
      const delimConfirmed = isTableDelimiterRow(next);
      const delimPartial = i + 1 === lines.length - 1 && /^\s*:?-+:?\s*\|[\s:\-|]*$/.test(next);
      if (delimConfirmed || delimPartial) {
        const cols = estimateTableCols(line);
        const res = scanStreamingTable(lines, i, cols, false);
        if (res.done) {
          flushText();
          segs.push({ kind: "table-done", markdown: res.markdown, cols });
          i = res.nextI;
          continue;
        }
        flushText();
        segs.push({ kind: "table-loading", cols });
        i = lines.length;
        continue;
      }
    }

    textBuf.push(line);
    i++;
  }

  flushText();
  return segs;
}
// === STREAMING-PARSER-END ===

function renderTextSegmentHTML(text, isLast) {
  const paras = String(text ?? "")
    .split(/\n{2,}/)
    .map((p) => p.trim())
    .filter((p) => p !== "");
  if (!paras.length) {
    return isLast ? '<span class="stream-cursor"></span>' : "";
  }
  return paras
    .map((p, idx) => {
      const cursor = isLast && idx === paras.length - 1 ? '<span class="stream-cursor"></span>' : "";
      return `<p class="stream-para">${esc(p)}${cursor}</p>`;
    })
    .join("");
}

function renderTableLoadingHTML(cols) {
  const n = Math.min(8, Math.max(2, Number(cols) || 3));
  const cell = '<span class="stream-table-cell-pulse"></span>';
  let html = '<thead><tr>';
  for (let c = 0; c < n; c++) html += `<th>${cell}</th>`;
  html += '</tr></thead><tbody>';
  for (let r = 0; r < 3; r++) {
    html += '<tr>';
    for (let c = 0; c < n; c++) html += `<td>${cell}</td>`;
    html += '</tr>';
  }
  html += '</tbody>';
  return `<div class="table-wrap stream-table-loading"><table>${html}</table></div>`;
}

function streamSegmentHTML(seg, isLast) {
  const isLastStr = String(isLast);
  let attrs = `data-seg-kind="${escAttr(seg.kind)}" data-is-last="${isLastStr}"`;
  let inner = "";
  if (seg.kind === "text") {
    attrs += ` data-raw="${escAttr(seg.text)}"`;
    inner = renderTextSegmentHTML(seg.text, isLast);
  } else if (seg.kind === "table-loading") {
    attrs += ` data-cols="${seg.cols}"`;
    inner = renderTableLoadingHTML(seg.cols) + (isLast ? '<span class="stream-cursor"></span>' : "");
  } else if (seg.kind === "table-done") {
    attrs += ` data-raw="${escAttr(seg.markdown)}"`;
    inner = `<div class="table-wrap stream-table-done">${renderMarkdown(seg.markdown)}</div>` + (isLast ? '<span class="stream-cursor"></span>' : "");
  }
  return `<div class="stream-seg" ${attrs}>${inner}</div>`;
}

function streamBlocksHTML(content) {
  const segs = splitStreamingSegments(content);
  if (!segs.length) {
    return '<div class="stream-seg" data-seg-kind="empty"><span class="stream-cursor"></span></div>';
  }
  return segs.map((seg, i) => streamSegmentHTML(seg, i === segs.length - 1)).join("");
}

function reconcileStreamContent(host, content) {
  const segs = splitStreamingSegments(content);
  if (!segs.length) {
    if (host.children.length !== 1 || !host.children[0] || host.children[0].dataset.segKind !== "empty") {
      host.innerHTML = '<div class="stream-seg" data-seg-kind="empty"><span class="stream-cursor"></span></div>';
    }
    return;
  }
  for (let i = 0; i < segs.length; i++) {
    const seg = segs[i];
    const isLast = i === segs.length - 1;
    const isLastStr = String(isLast);
    const child = host.children[i];
    if (child && child.dataset && child.dataset.segKind === seg.kind) {
      if (seg.kind === "table-loading") {
        if (child.dataset.cols === String(seg.cols) && child.dataset.isLast === isLastStr) continue;
      } else {
        const raw = seg.kind === "table-done" ? seg.markdown : seg.text;
        if (child.dataset.raw === raw && child.dataset.isLast === isLastStr) continue;
      }
    }
    const tmp = document.createElement("div");
    tmp.innerHTML = streamSegmentHTML(seg, isLast);
    const fresh = tmp.firstChild;
    if (child) host.replaceChild(fresh, child);
    else host.appendChild(fresh);
  }
  while (host.children.length > segs.length) {
    host.removeChild(host.lastChild);
  }
}

function renderStreaming(s, trailingSteps = [], botId = "", opts = {}) {
  const hasContent = Boolean(s && s.content);
  const bid = botId || (s && s.botId) || "";
  const head = renderTurnHeaderAndDrawers({
    steps: trailingSteps,
    botId: bid,
    turnKey: trailingSteps.length ? "act-" + trailingSteps[0].msg.seq : "stream-" + bid,
    inFlight: true,
    botState: opts.botState || "",
    currentActivity: opts.currentActivity || "",
    thoughtText: (s && s.reasoning) || "",
    thoughtKey: "th-stream-" + bid,
    thoughtStreaming: Boolean(s && s.reasoning) && !hasContent,
    streamThought: true,
    streaming: true,
    hasContent,
    interviewByCallId: opts.interviewByCallId,
  });
  const prose = hasContent ? `<div class="msg-content"><div id="stream-content" class="stream-blocks">${streamBlocksHTML(s.content)}</div></div>` : "";
  return `
    <div class="msg assistant final" id="msg-stream">
      ${head}
      ${prose}
    </div>`;
}

function computeActiveInterviewIds(thread) {
  const active = new Set();
  for (const m of thread.messages || []) {
    if (m.event_type === "interview_prompt") {
      const p = parseInterviewPrompt(m);
      if (p) active.add(p.id);
    } else if (m.event_type === "interview_response" && m.role === "user") {
      const id = extractEventAttr(m.content, "interview_id");
      if (id) active.delete(id);
    } else if (m.event_type === "user_message" || (!m.event_type && m.role === "user")) {
      active.clear();
    }
  }
  return active;
}

function computeActiveSecretIds(thread) {
  const active = new Set();
  for (const m of thread.messages || []) {
    if (m.event_type === "secret_prompt") {
      const p = parseSecretPrompt(m);
      if (p) active.add(p.id);
    } else if (m.event_type === "secret_response") {
      const id = extractEventAttr(m.content, "secret_id");
      if (id) active.delete(id);
    } else if (m.event_type === "user_message" || (!m.event_type && m.role === "user")) {
      active.clear();
    }
  }
  return active;
}

// Ordered Map (id -> { alert, seq, createdAt }) of still-undismissed alerts.
// CRITICAL: alerts persist across user messages and assistant replies — they are
// only cleared when an explicit alert_dismissed message arrives.
function computeActiveAlerts(thread) {
  const map = new Map();
  for (const m of thread.messages || []) {
    if (m.event_type === "user_alert") {
      const alert = parseUserAlert(m);
      if (alert) map.set(alert.id, { alert, seq: m.seq, createdAt: m.created_at || alert.created_at || "" });
    } else if (m.event_type === "alert_dismissed") {
      const id = extractEventAttr(m.content, "alert_id");
      if (id) map.delete(id);
    }
  }
  return { activeIds: new Set(map.keys()), activeList: [...map.values()] };
}

// Map ask_questions tool_call_id -> { status: "awaiting" | "answered", resultText }
// because interview_prompt messages render as standalone timeline cards outside
// `steps` rather than inside the activity group's `tool_result` list.
function computeInterviewStepMap(thread, activeIds, activeSecretIds) {
  const byPromptId = new Map();
  const bySecretId = new Map();
  const byCallId = new Map();
  for (const m of thread.messages || []) {
    if (m.event_type === "interview_prompt" && m.tool_call_id) {
      const p = parseInterviewPrompt(m);
      const promptId = p ? p.id : "";
      const awaiting = Boolean(promptId && activeIds && activeIds.has(promptId));
      const rec = {
        status: awaiting ? "awaiting" : "answered",
        resultText: awaiting ? "" : "Answered",
      };
      byCallId.set(m.tool_call_id, rec);
      if (promptId) byPromptId.set(promptId, rec);
    } else if (m.event_type === "secret_prompt" && m.tool_call_id) {
      const p = parseSecretPrompt(m);
      const secretId = p ? p.id : "";
      const awaiting = Boolean(secretId && activeSecretIds && activeSecretIds.has(secretId));
      const rec = {
        status: awaiting ? "awaiting" : "answered",
        resultText: awaiting ? "" : "Completed (zero-exposure)",
      };
      byCallId.set(m.tool_call_id, rec);
      if (secretId) bySecretId.set(secretId, rec);
    } else if (m.event_type === "user_alert" && m.tool_call_id) {
      const alert = parseUserAlert(m);
      byCallId.set(m.tool_call_id, {
        status: "done",
        resultText: alert ? `[${alert.severity}] ${alert.title}` : "Alert raised",
      });
    } else if (m.event_type === "interview_response" && m.role === "user") {
      const id = extractEventAttr(m.content, "interview_id");
      const rec = id ? byPromptId.get(id) : null;
      if (rec) {
        rec.status = "answered";
        const txt = unwrapEventContent(m.content).trim();
        if (txt) rec.resultText = txt;
      }
    } else if (m.event_type === "secret_response") {
      const id = extractEventAttr(m.content, "secret_id");
      const rec = id ? bySecretId.get(id) : null;
      if (rec) {
        rec.status = "answered";
        rec.resultText = "Completed (zero-exposure)";
      }
    }
  }
  return byCallId;
}

function renderTimeline(bot, thread, pod) {
  const botSt = botStateOf(bot);
  const liveStream = getStream(bot.id);
  const botWorking =
    botSt.state === "thinking" || botSt.state === "running_tool" || botSt.state === "compacting";
  const turnInFlight = botWorking || Boolean(liveStream);
  const { items, trailingSteps } = buildTimelineItems(thread, { attachTrailingToStream: turnInFlight });
  const activeIds = computeActiveInterviewIds(thread);
  const activeSecretIds = computeActiveSecretIds(thread);
  const activeAlerts = computeActiveAlerts(thread);
  const interviewByCallId = computeInterviewStepMap(thread, activeIds, activeSecretIds);
  const loadBtn = thread.hasMore
    ? `<button class="btn small load-older" data-action="load-older" data-bot-id="${escAttr(bot.id)}">↑ Load older messages</button>`
    : "";
  const loading = thread.loading
    ? `<div class="muted small" style="text-align:center; padding:8px"><span class="spinner"></span> Loading…</div>`
    : "";
  const body = items
    .map((it) => {
      if (it.kind === "checkpoint") return renderCheckpoint(it.cp);
      if (it.kind === "activity") return renderActivityStrip(it.steps, { inFlight: false, botId: bot.id, interviewByCallId });
      if (it.kind === "assistant_turn") return renderAssistantTurn(it.msg, it.steps, bot.id, { interviewByCallId });
      return renderMessage(it.msg, pod, { activeInterviewIds: activeIds, activeSecretIds, activeAlertIds: activeAlerts.activeIds });
    })
    .join("");
  const activeStream = turnInFlight ? liveStream || { botId: bot.id, content: "", reasoning: "" } : null;
  const stream = activeStream
    ? renderStreaming(activeStream, trailingSteps, bot.id, {
        interviewByCallId,
        botState: botSt.state,
        currentActivity: botSt.current_activity || "",
      })
    : "";
  const bottomCard = renderTaskBottomSummaryCard(bot, thread);
  return `${loadBtn}${loading}<div class="timeline">${body}${stream}${bottomCard}</div>`;
}

// ---------------------------------------------------------------------------
// 5. Thread mount & non-destructive region updates
// ---------------------------------------------------------------------------

function shortModel(full) {
  if (!full) return "";
  return full.split("/").pop();
}

function renderStatePill(s, bot) {
  if (s === "sleeping") return `<span class="thread-state-pill sleeping"></span>`;
  const st = botStateOf(bot);
  let label;
  if (s === "thinking") label = "Thinking…";
  else if (s === "running_tool") label = `Running ${st && st.current_activity ? st.current_activity + "…" : "tool…"}`;
  else if (s === "waiting_input") label = "Awaiting your answer";
  else if (s === "compacting") label = "Compacting…";
  else if (s === "paused_hops") label = "Paused";
  else label = s;
  return `<span class="thread-state-pill ${esc(s)}"><span class="dot"></span>${esc(label)}</span>`;
}

function taskStatusPillHTML(task) {
  const open = !task || task.task_status !== "closed";
  return `<span class="task-status-pill ${open ? "open" : "closed"}">${open ? "Open" : "Closed"}</span>`;
}

function renderThreadHead(bot, s, isActive) {
  const pod = findPodForBot(bot.id);
  const locked = isPodLocked(pod);
  const modelFull = bot.model || (state.me && state.me.default_model) || "";
  return `
    <div class="thread-head">
      <div class="thread-title">
        <span class="name">${esc(bot.display_name || bot.name)}</span>
        <span class="desc">${esc(bot.description || "")}</span>
      </div>
      <div class="thread-state">
        ${locked ? "" : renderStatePill(s, bot)}
        ${modelFull ? `<span class="model-tag" title="${escAttr(modelFull)}">${esc(shortModel(modelFull))}</span>` : ""}
      </div>
      <div class="thread-actions">
        ${!isNarrowWorkspace() && activeWorkspaceView() === "hidden" ? renderWsViewPill() : ""}
        ${isNarrowWorkspace() ? renderPaneSwitcher() : ""}
        ${locked ? "" : `<button class="btn small ghost" data-action="schedules" data-bot-id="${escAttr(bot.id)}">Schedules</button>`}
        ${locked ? "" : `<button class="btn small ghost" data-action="compact" data-bot-id="${escAttr(bot.id)}" ${isActive ? "disabled" : ""}>${s === "compacting" ? "Compacting…" : "Compact"}</button>`}
        ${!locked && isActive ? `<button class="btn danger small" data-action="stop" data-bot-id="${escAttr(bot.id)}">■ Stop</button>` : ""}
      </div>
    </div>`;
}

function pauseBanner() {
  const bot = selectedBot();
  const max = (state.me && state.me.max_bot_hops) || 12;
  return `
    <div class="pause-banner">
      <span style="font-size:16px">⛔</span>
      <span class="text">Hop limit reached (MAX_BOT_HOPS=${esc(max)}) — the autonomous bot-to-bot chain is paused. Resume to continue the chain.</span>
      <button class="btn small primary" data-action="resume-hops" data-bot-id="${escAttr(bot.id)}">Resume Autonomous Chain</button>
    </div>`;
}

function emptyState() {
  return `<div class="empty"><div class="big">▸_</div><div>Select a bot, or create a Pod and a bot to get started.</div></div>`;
}

let turnNavScrollHideTimer = null;

function bumpTurnNavScrollActive() {
  const stage = $("#main .thread-stage");
  if (!stage) return;
  stage.classList.add("turn-nav-active");
  if (turnNavScrollHideTimer) clearTimeout(turnNavScrollHideTimer);
  turnNavScrollHideTimer = setTimeout(() => {
    turnNavScrollHideTimer = null;
    const curStage = $("#main .thread-stage");
    if (curStage) curStage.classList.remove("turn-nav-active");
  }, 1000);
}

// Mount the full thread skeleton with stable regions. Called only when the
// selected bot changes (or on the very first selection) so the composer
// textarea is never torn down while the user is typing.
function mountThread(bot, pod, opts = {}) {
  if (turnNavScrollHideTimer) {
    clearTimeout(turnNavScrollHideTimer);
    turnNavScrollHideTimer = null;
  }
  $("#main").innerHTML = `
    <div class="thread">
      <div id="thread-banner-slot"></div>
      <div class="thread-stage">
        <div class="thread-scroll" id="thread-scroll"></div>
        <div class="turn-nav-hud" id="turn-nav-hud" hidden></div>
        <button type="button" class="turn-nav-btn up" id="turn-nav-up" data-action="jump-turn-prev" title="Previous user turn" aria-label="Jump to previous user turn" hidden>
          <svg width="14" height="14" viewBox="0 0 16 16" fill="none" aria-hidden="true"><path d="M3.5 10L8 5.5L12.5 10" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"/></svg>
        </button>
        <button type="button" class="turn-nav-btn down" id="turn-nav-down" data-action="jump-turn-next" title="Next user turn" aria-label="Jump to next user turn" hidden>
          <svg width="14" height="14" viewBox="0 0 16 16" fill="none" aria-hidden="true"><path d="M3.5 6L8 10.5L12.5 6" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"/></svg>
        </button>
        <button class="latest-pill" id="latest-pill" data-action="scroll-latest" hidden>↓ Latest</button>
      </div>
      <div id="thread-composer-slot"></div>
    </div>`;
  updateThreadHead(bot);
  updateThreadBanner(bot, pod);
  updateThreadTimeline(bot, pod, { scroll: opts.scroll ?? "bottom" });
  mountComposer(bot);
  const scrollEl = $("#thread-scroll");
  if (scrollEl) {
    let lastScrollTop = scrollEl.scrollTop;
    let userScrolled = false;
    scrollEl.addEventListener("scroll", () => {
      syncLatestPill(scrollEl);
      scheduleUpdateTurnNav();
      if (userScrolled && Math.abs(scrollEl.scrollTop - lastScrollTop) > 1) {
        bumpTurnNavScrollActive();
      }
      lastScrollTop = scrollEl.scrollTop;
    });
    scrollEl.addEventListener("wheel", () => {
      userScrolled = true;
      clearTurnJumpPending();
    }, { passive: true });
    scrollEl.addEventListener("touchstart", () => {
      userScrolled = true;
      clearTurnJumpPending();
    }, { passive: true });
    scrollEl.addEventListener("keydown", () => {
      userScrolled = true;
      clearTurnJumpPending();
    });
    if (turnNavObserver) turnNavObserver.disconnect();
    turnNavObserver = new ResizeObserver(() => {
      syncLatestPill(scrollEl);
      scheduleUpdateTurnNav();
    });
    turnNavObserver.observe(scrollEl);
    syncLatestPill(scrollEl);
  }
  scheduleUpdateTurnNav();
}

function updateThreadHead(_bot) {
  renderHeader();
}

function updateThreadBanner(bot, pod) {
  const slot = $("#thread-banner-slot");
  if (!slot) return;
  const autoLockHTML = computeExpiringUnlockedPods()
    .map((info) => renderAutoLockWarningBanner(info))
    .join("");
  // A locked encrypted Pod renders a full-pane lock screen instead of the
  // timeline, so suppress bot-scoped alerts and pause banners while locked,
  // while still surfacing global <20% FIDO auto-lock warnings for any other
  // unlocked encrypted Pods.
  if (!bot || isPodLocked(pod)) {
    slot.innerHTML = autoLockHTML;
    return;
  }
  const s = botStateOf(bot).state;
  const thread = getThread(bot.id);
  const paused = s === "paused_hops" || (thread.pausedEvents && thread.pausedEvents.length > 0);
  const { activeList } = computeActiveAlerts(thread);
  const alertHTML = activeList.map((item) => renderPinnedAlertBanner(bot, item)).join("");
  slot.innerHTML = autoLockHTML + alertHTML + (paused ? pauseBanner() : "");
}

function isNearBottom(el) {
  return el.scrollHeight - el.scrollTop - el.clientHeight <= 48;
}
function isThreadSyncing() {
  if (state.syncingOnResume) return true;
  if (state.sse === "connecting") return true;
  if (state.selectedBotId) {
    const thread = state.threads.get(state.selectedBotId);
    if (thread && thread.loading && !thread.loadingOlder) return true;
  }
  return false;
}
function showLatestPill(show) {
  const pill = $("#latest-pill");
  if (pill) pill.hidden = !show;
}
function syncLatestPill(el) {
  const pill = $("#latest-pill");
  if (!pill) return;
  const scrollEl = el || $("#thread-scroll");
  if (!scrollEl || scrollEl.querySelector(".thread-locked-screen")) {
    pill.hidden = true;
    return;
  }
  if (isThreadSyncing()) {
    if (pill.dataset.mode !== "loading") {
      pill.dataset.mode = "loading";
      pill.classList.add("is-loading");
      pill.disabled = true;
      pill.innerHTML = `<span class="spinner" aria-hidden="true"></span><span>Loading…</span>`;
    }
    pill.hidden = false;
    return;
  }
  if (pill.dataset.mode !== "latest") {
    pill.dataset.mode = "latest";
    pill.classList.remove("is-loading");
    pill.disabled = false;
    pill.textContent = "↓ Latest";
  }
  const scrollable = scrollEl.scrollHeight - scrollEl.clientHeight > 48;
  pill.hidden = !(scrollable && !isNearBottom(scrollEl));
}
function scrollToLatest() {
  const el = $("#thread-scroll");
  if (el) {
    el.scrollTop = el.scrollHeight;
    showLatestPill(false);
  }
}

// ---- User-turn thread margin navigation (↑ / ↓) -----------------------------
const TURN_NAV_TOP_PAD = 14;
const TURN_NAV_EPS = 6;
let turnJumpPending = null; // { top, until } while a smooth jump is in flight
let turnNavObserver = null;
let turnNavRAF = 0;

function clearTurnJumpPending() {
  turnJumpPending = null;
}

// Compute each user turn's clamped scroll destination. Clamping rawTop to
// maxScroll is critical: a turn near the bottom can have rawTop > maxScroll, and
// comparing against the unclamped value would leave the down arrow stuck on.
// Each target carries its 1-based turnIndex and totalTurns for the HUD flash.
function computeTurnTargets(scrollEl) {
  const targets = [];
  if (!scrollEl) return targets;
  const maxScroll = Math.max(0, scrollEl.scrollHeight - scrollEl.clientHeight);
  const scrollRect = scrollEl.getBoundingClientRect();
  const turnEls = [...scrollEl.querySelectorAll(".msg.user, .msg.interview-response")];
  const totalTurns = turnEls.length;
  turnEls.forEach((el, idx) => {
    const rawTop = Math.max(0, scrollEl.scrollTop + (el.getBoundingClientRect().top - scrollRect.top) - TURN_NAV_TOP_PAD);
    const targetTop = Math.min(maxScroll, rawTop);
    targets.push({ el, rawTop, targetTop, turnIndex: idx + 1, totalTurns });
  });
  return targets;
}

// Dedupe turns that share the exact same clamped targetTop (a bottom cluster
// collapses to maxScroll) so prev/next stepping compares cleanly. When several
// collapse to one top, keep the LAST turn's metadata (the most recent one).
function dedupeTurnTargets(targets) {
  const seen = new Set();
  const out = [];
  for (const t of targets) {
    if (seen.has(t.targetTop)) {
      const last = out[out.length - 1];
      if (last && last.targetTop === t.targetTop) out[out.length - 1] = t;
      continue;
    }
    seen.add(t.targetTop);
    out.push(t);
  }
  return out;
}

function turnNavStateForTop(scrollEl, targets, refTop) {
  const maxScroll = Math.max(0, scrollEl.scrollHeight - scrollEl.clientHeight);
  const hasPrev = maxScroll > TURN_NAV_EPS && targets.some((t) => t.targetTop < refTop - TURN_NAV_EPS);
  // `↓` stays available one extra step: from the last user turn's top down to
  // the very bottom of the thread (an assistant reply may extend below it).
  const hasNext = targets.length > 0 && maxScroll > TURN_NAV_EPS && refTop < maxScroll - TURN_NAV_EPS;
  return { hasPrev, hasNext };
}

function updateTurnNav() {
  const scrollEl = $("#thread-scroll");
  const up = $("#turn-nav-up");
  const down = $("#turn-nav-down");
  const hud = $("#turn-nav-hud");
  if (!scrollEl) return;
  const pod = selectedPod();
  if (pod && isPodLocked(pod)) {
    if (up) up.hidden = true;
    if (down) down.hidden = true;
    if (hud) hud.hidden = true;
    const pill = $("#latest-pill");
    if (pill) pill.hidden = true;
    return;
  }
  const targets = dedupeTurnTargets(computeTurnTargets(scrollEl));
  const { hasPrev, hasNext } = turnNavStateForTop(scrollEl, targets, scrollEl.scrollTop);
  if (up) up.hidden = !hasPrev;
  if (down) down.hidden = !hasNext;
}

function scheduleUpdateTurnNav() {
  if (turnNavRAF) return;
  turnNavRAF = requestAnimationFrame(() => {
    turnNavRAF = 0;
    updateTurnNav();
  });
}

let turnNavHudTimer = 0;
function flashTurnNavHud(label, dir) {
  const hud = $("#turn-nav-hud");
  if (!hud) return;
  hud.textContent = label;
  hud.dataset.pos = dir < 0 ? "up" : "down";
  hud.hidden = false;
  hud.classList.remove("visible");
  // Force a reflow so the pop/fade animation restarts on rapid clicks.
  void hud.offsetWidth;
  hud.classList.add("visible");
  if (turnNavHudTimer) clearTimeout(turnNavHudTimer);
  turnNavHudTimer = setTimeout(() => {
    hud.hidden = true;
    hud.classList.remove("visible");
  }, 1150);
}

// Elapsed age for the extra `↓` step to the very bottom: prefer the thread's
// very last message (an assistant reply below the final prompt), else the last
// user turn's created_at.
function lastThreadElapsedAgo(targets) {
  const bot = selectedBot();
  if (bot) {
    const thread = getThread(bot.id);
    const msgs = thread.messages || [];
    const lastMsg = msgs[msgs.length - 1];
    if (lastMsg && lastMsg.created_at) return fmtTurnElapsedAgo(lastMsg.created_at);
  }
  const lastTurn = targets[targets.length - 1];
  return fmtTurnElapsedAgo(lastTurn && lastTurn.el && lastTurn.el.dataset ? lastTurn.el.dataset.createdAt : "");
}

function jumpUserTurn(dir) {
  const scrollEl = $("#thread-scroll");
  if (!scrollEl) return;
  bumpTurnNavScrollActive();
  const targets = computeTurnTargets(scrollEl);
  if (!targets.length) return;
  const totalTurns = targets[0].totalTurns || targets.length;
  const maxScroll = Math.max(0, scrollEl.scrollHeight - scrollEl.clientHeight);
  const inFlight = turnJumpPending && Date.now() < turnJumpPending.until;
  const refTop = inFlight ? turnJumpPending.top : scrollEl.scrollTop;

  if (dir === 1) {
    const next = targets.find((t) => t.targetTop > refTop + TURN_NAV_EPS) || null;
    if (next) {
      turnJumpPending = { top: next.targetTop, until: Date.now() + 700 };
      scrollEl.scrollTo({ top: next.targetTop, behavior: "smooth" });
      next.el.classList.add("turn-jump-flash");
      setTimeout(() => next.el.classList.remove("turn-jump-flash"), 700);
      const ago = fmtTurnElapsedAgo(next.el && next.el.dataset ? next.el.dataset.createdAt : "");
      flashTurnNavHud(`${next.turnIndex}/${totalTurns}${ago ? " " + ago : ""}`, 1);
    } else if (refTop < maxScroll - TURN_NAV_EPS) {
      // No user turn below: one more click to the very bottom of the thread.
      turnJumpPending = { top: maxScroll, until: Date.now() + 700 };
      scrollEl.scrollTo({ top: maxScroll, behavior: "smooth" });
      showLatestPill(false);
      const lastAgo = lastThreadElapsedAgo(targets);
      flashTurnNavHud(`${totalTurns}/${totalTurns} ↓${lastAgo ? " " + lastAgo : ""}`, 1);
    } else {
      return;
    }
  } else {
    let chosen = null;
    for (let i = targets.length - 1; i >= 0; i--) {
      if (targets[i].targetTop < refTop - TURN_NAV_EPS) {
        chosen = targets[i];
        break;
      }
    }
    if (!chosen) return;
    turnJumpPending = { top: chosen.targetTop, until: Date.now() + 700 };
    scrollEl.scrollTo({ top: chosen.targetTop, behavior: "smooth" });
    chosen.el.classList.add("turn-jump-flash");
    setTimeout(() => chosen.el.classList.remove("turn-jump-flash"), 700);
    const ago = fmtTurnElapsedAgo(chosen.el && chosen.el.dataset ? chosen.el.dataset.createdAt : "");
    flashTurnNavHud(`${chosen.turnIndex}/${totalTurns}${ago ? " " + ago : ""}`, -1);
  }

  // Reflect the destination immediately so rapid clicks keep stepping.
  const { hasPrev, hasNext } = turnNavStateForTop(scrollEl, targets, turnJumpPending.top);
  const up = $("#turn-nav-up");
  const down = $("#turn-nav-down");
  if (up) up.hidden = !hasPrev;
  if (down) down.hidden = !hasNext;
}

// Auto-advance scroll while a reply streams, but keep the TOP of the turn
// visible (pinned just below the top of the scroll area) once the response
// grows taller than the viewport, so the user can read from line 1.
function scrollForStreamingTurn(scrollEl, anchorEl) {
  if (!scrollEl || !anchorEl) return;
  const TOP_PAD = 12;
  const scrollRect = scrollEl.getBoundingClientRect();
  const anchorRect = anchorEl.getBoundingClientRect();
  const maxScrollTopVisible = Math.max(0, scrollEl.scrollTop + (anchorRect.top - scrollRect.top) - TOP_PAD);
  const bottomScroll = Math.max(0, scrollEl.scrollHeight - scrollEl.clientHeight);
  const target = Math.min(bottomScroll, maxScrollTopVisible);
  const nearBottom = isNearBottom(scrollEl);
  const belowTurn = scrollEl.scrollTop + scrollEl.clientHeight >= maxScrollTopVisible - 60;
  if (nearBottom || belowTurn) {
    if (target > scrollEl.scrollTop) scrollEl.scrollTop = target;
  }
  showLatestPill(!isNearBottom(scrollEl));
}

function snapshotActivityScroll(root) {
  const snap = { strips: {}, thoughts: {} };
  root.querySelectorAll(".activity-strip-body[data-strip-key]").forEach((el) => {
    snap.strips[el.dataset.stripKey] = {
      scrollTop: el.scrollTop,
      atBottom: el.scrollHeight - el.scrollTop - el.clientHeight < 32,
    };
  });
  root.querySelectorAll(".turn-drawer.thought[data-thought-key]").forEach((el) => {
    snap.thoughts[el.dataset.thoughtKey] = {
      scrollTop: el.scrollTop,
      atBottom: el.scrollHeight - el.scrollTop - el.clientHeight < 36,
    };
  });
  return snap;
}

function restoreActivityScroll(root, snap) {
  const strips = (snap && snap.strips) || {};
  const thoughts = (snap && snap.thoughts) || {};
  root.querySelectorAll(".activity-strip-body[data-strip-key]").forEach((el) => {
    const s = strips[el.dataset.stripKey];
    if (!s) return;
    const strip = el.closest(".activity-strip");
    const inFlight = el.dataset.inFlight === "1" || Boolean(strip && strip.classList.contains("in-flight"));
    if (s.atBottom && inFlight) el.scrollTop = el.scrollHeight;
    else el.scrollTop = s.scrollTop;
  });
  root.querySelectorAll(".turn-drawer.thought[data-thought-key]").forEach((el) => {
    const s = thoughts[el.dataset.thoughtKey];
    if (!s) {
      if (el.id === "stream-reasoning") el.scrollTop = el.scrollHeight;
      return;
    }
    if (s.atBottom && el.id === "stream-reasoning") el.scrollTop = el.scrollHeight;
    else el.scrollTop = s.scrollTop;
  });
  const liveThought = root.querySelector("#stream-thought-live");
  if (liveThought && !liveThought.hidden) {
    liveThought.scrollTop = liveThought.scrollHeight;
  }
}

function updateThreadTimeline(bot, pod, opts = {}) {
  const scrollEl = $("#thread-scroll");
  if (!scrollEl) return;
  if (isPodLocked(pod)) {
    scrollEl.innerHTML = renderLockedThreadScreen(pod, bot);
    showLatestPill(false);
    return;
  }
  const nearBottom = isNearBottom(scrollEl);
  const prevScroll = scrollEl.scrollTop;
  const activitySnap = snapshotActivityScroll(scrollEl);
  scrollEl.innerHTML = renderTimeline(bot, getThread(bot.id), pod);
  hydrateVisuals(scrollEl, pod);
  wireInterviews(scrollEl);
  wireSecrets(scrollEl);
  restoreActivityScroll(scrollEl, activitySnap);
  if (opts.scroll === "stream") {
    const streamEl = scrollEl.querySelector("#msg-stream");
    if (streamEl) scrollForStreamingTurn(scrollEl, streamEl);
    else scrollEl.scrollTop = scrollEl.scrollHeight;
  } else if (opts.scroll === "assistant") {
    const msgEl = opts.targetMsgSeq != null ? scrollEl.querySelector(`#msg-${opts.targetMsgSeq}`) : null;
    if (msgEl) scrollForStreamingTurn(scrollEl, msgEl);
    else scrollEl.scrollTop = scrollEl.scrollHeight;
  } else if (opts.scroll === "bottom") {
    const streamEl = scrollEl.querySelector("#msg-stream");
    if (streamEl) {
      // Pinning the top of a streaming reply so it stays readable as it grows.
      scrollForStreamingTurn(scrollEl, streamEl);
    } else if (nearBottom) {
      scrollEl.scrollTop = scrollEl.scrollHeight;
    } else {
      showLatestPill(true);
    }
  } else {
    scrollEl.scrollTop = prevScroll;
  }
  syncLatestPill(scrollEl);
  scheduleUpdateTurnNav();
}

function renderMain(opts = {}) {
  const bot = selectedBot();
  const pod = selectedPod();
  if (!bot && pod && isPodLocked(pod)) {
    state.mountedBotId = null;
    $("#main").innerHTML = `<div class="thread"><div id="thread-banner-slot"></div><div class="thread-stage"><div class="thread-scroll" id="thread-scroll">${renderLockedThreadScreen(pod)}</div></div></div>`;
    updateThreadBanner(null, pod);
    renderHeader();
    applyWorkspaceLayout();
    return;
  }
  if (!bot || !pod) {
    state.mountedBotId = null;
    $("#main").innerHTML = `<div class="thread"><div id="thread-banner-slot"></div><div class="thread-stage">${emptyState()}</div></div>`;
    updateThreadBanner(null, null);
    renderHeader();
    applyWorkspaceLayout();
    return;
  }
  if (state.mountedBotId !== bot.id) {
    state.mountedBotId = bot.id;
    mountThread(bot, pod, opts);
  } else {
    updateThreadHead(bot);
    updateThreadBanner(bot, pod);
    updateThreadTimeline(bot, pod, opts);
    const composerSlot = $("#thread-composer-slot");
    if (composerSlot) {
      if (isPodLocked(pod)) {
        composerSlot.innerHTML = "";
        composerSlot.hidden = true;
      } else {
        composerSlot.hidden = false;
        if (!composerSlot.querySelector(".composer")) {
          mountComposer(bot);
        } else {
          const ta = $("#composer-input");
          if (ta) ta.placeholder = "Message " + botLabel(bot) + "…";
        }
      }
    }
  }
  syncWorkspacePane();
}

function renderAll() {
  renderHeader();
  renderSidebar();
  renderMain({ scroll: "bottom" });
}

function syncComposerMobileState() {
  const composer = $("#thread-composer-slot .composer");
  const ta = $("#composer-input");
  if (!composer || !ta) return;
  const botId = composer.dataset.botId || state.selectedBotId || "";
  const hasAtts = Boolean(botId && getAttachments(botId).length > 0);
  const hasText = ta.value.trim().length > 0;
  const focused = document.activeElement === ta;
  composer.classList.toggle("has-content", hasText || hasAtts);
  composer.classList.toggle("is-focused", focused);
}

function autosize(ta) {
  if (!ta) return;
  if (!ta.value) {
    ta.style.height = "";
    if (ta.id === "composer-input") syncComposerMobileState();
    return;
  }
  ta.style.height = "auto";
  const maxH = window.innerWidth <= 640 ? Math.min(132, Math.max(72, Math.round(window.innerHeight * 0.28))) : 200;
  ta.style.height = Math.min(ta.scrollHeight, maxH) + "px";
  if (ta.id === "composer-input") syncComposerMobileState();
}

// ---------------------------------------------------------------------------
// 6. Composer (attachments, paste/drop, draw, interview kickoff)
// ---------------------------------------------------------------------------

function renderAttachmentChips(atts) {
  if (!atts.length) return "";
  return atts
    .map((a, i) => {
      if (a.kind === "file") {
        const meta = a.uploading
          ? a.pct >= 0
            ? `Uploading ${a.pct}%…`
            : "Uploading…"
          : fmtBytes(a.size || 0);
        return `
    <div class="att-chip att-chip-file ${a.uploading ? "uploading" : ""}" title="${escAttr(a.path || a.name)}">
      <span class="att-file-icon">${a.uploading ? `<span class="spinner"></span>` : fileIcon(a.name)}</span>
      <button type="button" class="att-file-info" ${a.uploading ? "disabled" : `data-action="ws-open-file" data-path="${escAttr(a.path)}"`} title="${escAttr(a.uploading ? `Uploading ${a.name}…` : `Open ${a.path} in File Viewer`)}">
        <span class="att-file-name">${esc(a.name)}</span>
        <span class="att-file-meta">${esc(meta)}</span>
      </button>
      <button type="button" class="att-file-remove" data-action="remove-attachment" data-index="${i}" title="Remove">×</button>
    </div>`;
      }
      return `
    <div class="att-chip">
      <img src="${escAttr(a.url)}" alt="attachment" />
      <div class="att-chip-actions">
        <button type="button" class="att-chip-btn" data-action="annotate-attachment" data-index="${i}" title="Annotate">✏️</button>
        <button type="button" class="att-chip-btn" data-action="remove-attachment" data-index="${i}" title="Remove">×</button>
      </div>
    </div>`;
    })
    .join("");
}

function voiceMicTitle() {
  if (!sttEnabled()) return "Voice input not configured — run 'just transcribe-up' and set RATCHET_STT_BASE_URL";
  return pushToTalkEnabled()
    ? "Record voice (Alt+M, or hold Spacebar when input is unfocused)"
    : "Record voice (Alt+M)";
}

function renderComposer(bot) {
  const draft = state.composerDrafts.get(bot.id) || "";
  const atts = getAttachments(bot.id);
  const sttOn = sttEnabled();
  const settingsActive = composerSettingsActive(bot);
  const micTitle = voiceMicTitle();
  const micBtn = `<button type="button" class="btn voice-btn ${sttOn ? "" : "stt-disabled"}" id="voice-mic-btn" data-action="voice-toggle" aria-label="${escAttr(micTitle)}" title="${escAttr(micTitle)}">🎙</button>`;
  return `
    <div class="composer" data-bot-id="${escAttr(bot.id)}">
      <input type="file" id="composer-file" accept="image/*" hidden />
      <input type="file" id="composer-generic-file" multiple hidden />
      <div id="voice-bar-slot" class="voice-bar-slot"></div>
      <div id="composer-attachments" class="composer-attachments" ${atts.length ? "" : "hidden"}>${renderAttachmentChips(atts)}</div>
      <div class="composer-inner">
        <div class="composer-menu-wrap">
          <button type="button" class="btn composer-icon-btn" id="composer-plus-btn" data-action="toggle-attach-menu" aria-label="Add attachment" title="Draw, attach image, or upload file" aria-expanded="false">+</button>
          <div class="composer-popover left" id="composer-attach-menu" hidden>
            <button type="button" class="composer-menu-item" data-action="open-draw"><span class="mi-icon">✏️</span><span>Draw</span></button>
            <button type="button" class="composer-menu-item" data-action="open-image-picker"><span class="mi-icon">🖼</span><span>Add Image</span></button>
            <button type="button" class="composer-menu-item" data-action="open-file-picker"><span class="mi-icon">📎</span><span>Add File</span></button>
          </div>
        </div>
        <div class="composer-input-wrap">
          <textarea id="composer-input" rows="1" enterkeyhint="send" placeholder="Message ${esc(botLabel(bot))}…"></textarea>
          <div class="slash-autocomplete" id="slash-autocomplete" role="listbox" aria-label="Slash commands" hidden></div>
        </div>
        <div class="composer-menu-wrap">
          <button type="button" class="btn composer-icon-btn composer-settings-btn ${settingsActive ? "has-active" : ""}" id="composer-settings-btn" data-action="toggle-input-settings" aria-label="Input settings" title="Input settings" aria-expanded="false"><svg width="16" height="16" viewBox="0 0 16 16" fill="none" aria-hidden="true" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"><path d="M2 4h4M10 4h4M2 8h1M11 8h3M2 12h7M13 12h1"/><circle cx="8" cy="4" r="1.7"/><circle cx="10" cy="8" r="1.7"/><circle cx="11" cy="12" r="1.7"/></svg></button>
          <div class="composer-popover right" id="composer-settings-menu" hidden>${renderComposerSettingsMenu(bot)}</div>
        </div>
        ${micBtn}
        <button class="btn primary" id="send-btn" title="Enter or Ctrl+Enter to send · Shift+Enter for newline">Send</button>
      </div>
    </div>`;
}

function closeComposerMenus(opts = {}) {
  let wasOpen = false;
  const active = document.activeElement;
  for (const menuId of ["composer-attach-menu", "composer-settings-menu"]) {
    const menu = $("#" + menuId);
    if (menu) {
      if (!menu.hidden) wasOpen = true;
      if (active && menu.contains(active) && typeof active.blur === "function") active.blur();
      menu.hidden = true;
    }
  }
  for (const btnId of ["composer-plus-btn", "composer-settings-btn"]) {
    const btn = $("#" + btnId);
    if (btn) {
      if (active === btn && typeof btn.blur === "function") btn.blur();
      btn.setAttribute("aria-expanded", "false");
      btn.classList.remove("menu-open");
    }
  }
  if (wasOpen) popMobileBackLayer("composer-menu", Boolean(opts.fromPopstate));
}

function toggleComposerMenu(menuId, btnId) {
  const menu = $("#" + menuId);
  const btn = $("#" + btnId);
  if (!menu) return;
  const otherMenuId = menuId === "composer-attach-menu" ? "composer-settings-menu" : "composer-attach-menu";
  const otherBtnId = menuId === "composer-attach-menu" ? "composer-settings-btn" : "composer-plus-btn";
  const otherMenu = $("#" + otherMenuId);
  if (otherMenu) otherMenu.hidden = true;
  const otherBtn = $("#" + otherBtnId);
  if (otherBtn) {
    otherBtn.setAttribute("aria-expanded", "false");
    otherBtn.classList.remove("menu-open");
  }
  const willOpen = menu.hidden;
  menu.hidden = !willOpen;
  if (btn) {
    btn.setAttribute("aria-expanded", willOpen ? "true" : "false");
    btn.classList.toggle("menu-open", willOpen);
  }
  if (isNarrowWorkspace()) {
    if (willOpen) pushMobileBackLayer("composer-menu");
    else popMobileBackLayer("composer-menu");
  }
}

function mountComposer(bot) {
  const slot = $("#thread-composer-slot");
  if (!slot) return;
  const pod = findPodForBot(bot.id);
  if (isPodLocked(pod)) {
    // No composer while the encrypted Pod is locked: hide it entirely so no
    // prompt can be typed and no draft survives in the DOM.
    slot.innerHTML = "";
    slot.hidden = true;
    return;
  }
  slot.hidden = false;
  slot.innerHTML = renderComposer(bot);
  hideSlashAutocomplete();
  const ta = $("#composer-input");
  if (ta) {
    ta.value = state.composerDrafts.get(bot.id) || "";
    autosize(ta);
  }
  wireComposer(bot);
}

function updateComposerAttachments(bot) {
  const host = $("#composer-attachments");
  if (!host) return;
  const atts = getAttachments(bot.id);
  host.innerHTML = renderAttachmentChips(atts);
  host.hidden = atts.length === 0;
  syncComposerMobileState();
}

function wireComposer(bot) {
  const composer = $("#thread-composer-slot .composer");
  if (!composer) return;
  const ta = $("#composer-input");
  const fileInput = $("#composer-file");
  const sendBtn = $("#send-btn");
  if (ta) {
    ta.addEventListener("keydown", (e) => {
      if (handleSlashAutocompleteKeydown(e, ta, bot.id)) return;
      if (e.key === "Escape" && voice.state !== "recording") {
        e.preventDefault();
        e.stopPropagation();
        closeComposerMenus();
        ta.blur();
        return;
      }
      if (e.key === "Enter" && !e.shiftKey && !e.isComposing) {
        e.preventDefault();
        submitComposer();
      }
    });
    ta.addEventListener("input", (e) => {
      autosize(ta);
      state.composerDrafts.set(bot.id, ta.value);
      persistComposerDrafts();
      if (!(e && e.isComposing)) updateSlashAutocomplete(ta);
    });
    ta.addEventListener("compositionend", () => updateSlashAutocomplete(ta));
    ta.addEventListener("focus", () => {
      closeComposerMenus();
      syncComposerMobileState();
      requestAnimationFrame(() => autosize(ta));
      updateSlashAutocomplete(ta);
    });
    ta.addEventListener("blur", () => {
      hideSlashAutocomplete();
      syncComposerMobileState();
      requestAnimationFrame(() => autosize(ta));
    });
    ta.addEventListener("paste", (e) => handleComposerPaste(e, bot));
  }
  const slashPop = $("#slash-autocomplete");
  if (slashPop) {
    slashPop.addEventListener("pointerdown", (e) => {
      const item = e.target.closest("[data-slash-name]");
      if (!item) return;
      // Keep the composer focused so a tap on an item does not blur (and hide)
      // the popup before the selection can be applied.
      e.preventDefault();
      completeSlashCommand(item.dataset.slashName, ta, bot.id);
    });
  }
  if (sendBtn) sendBtn.addEventListener("click", submitComposer);
  if (fileInput)
    fileInput.addEventListener("change", () => {
      const f = fileInput.files && fileInput.files[0];
      if (f) attachFile(bot, f);
      fileInput.value = "";
    });
  const genericFileInput = $("#composer-generic-file");
  if (genericFileInput) {
    genericFileInput.addEventListener("change", () => {
      const files = [...(genericFileInput.files || [])];
      if (files.length) void attachGenericFiles(bot, files);
      genericFileInput.value = "";
    });
  }
  composer.addEventListener("dragover", (e) => {
    if (hasWsPathDrag(e)) return; // yield to the #main workspace-reference drop logic
    e.preventDefault();
    composer.classList.add("drag-over");
  });
  composer.addEventListener("dragleave", (e) => {
    if (!hasWsPathDrag(e)) composer.classList.remove("drag-over");
  });
  composer.addEventListener("drop", (e) => {
    if (hasWsPathDrag(e)) return; // yield to the #main workspace-reference drop logic
    e.preventDefault();
    composer.classList.remove("drag-over");
    const dropped = [...(e.dataTransfer && e.dataTransfer.files ? e.dataTransfer.files : [])];
    const images = dropped.filter((x) => x.type && x.type.startsWith("image/"));
    const others = dropped.filter((x) => !(x.type && x.type.startsWith("image/")));
    for (const img of images) void attachFile(bot, img);
    if (others.length) void attachGenericFiles(bot, others);
  });
  autosize(ta);
}

function handleComposerPaste(e, bot) {
  const items = e.clipboardData && e.clipboardData.items;
  if (!items) return;
  for (const it of items) {
    if (it.type.startsWith("image/")) {
      const f = it.getAsFile();
      if (f) {
        e.preventDefault();
        attachFile(bot, f);
        return;
      }
    }
  }
}

function fileToDataURL(file) {
  return new Promise((resolve, reject) => {
    const r = new FileReader();
    r.onload = () => resolve(r.result);
    r.onerror = () => reject(new Error("Could not read file"));
    r.readAsDataURL(file);
  });
}

async function uploadMedia(pod, dataURL, filename) {
  return api(`/api/pods/${pod.id}/media`, { method: "POST", body: { filename, data_url: dataURL } });
}

async function attachFile(bot, file) {
  if (!file || !file.type.startsWith("image/")) {
    toast("Please choose an image", "error");
    return;
  }
  const pod = selectedPod();
  if (!pod) {
    toast("No Pod context available", "error");
    return;
  }
  try {
    const dataURL = await fileToDataURL(file);
    const ext = (file.name.split(".").pop() || "png").toLowerCase().replace(/[^a-z0-9]/g, "") || "png";
    const filename = `upload-${Date.now()}-${Math.floor(Math.random() * 10000)}.${ext}`;
    const res = await uploadMedia(pod, dataURL, filename);
    getAttachments(bot.id).push(res);
    updateComposerAttachments(bot);
    toast("Image attached", "ok");
  } catch (e) {
    toast(e.message, "error");
  }
}

function sanitizeUploadedFileName(rawName) {
  let base = String(rawName || "")
    .replace(/\\/g, "/")
    .split("/")
    .filter(Boolean)
    .pop() || "";
  base = base.replace(/[\x00-\x1f\x7f/\\]+/g, "_").trim();
  if (!base || base === "." || base === "..") return `upload-${Date.now()}.bin`;
  return base;
}

function uniqueComposerUploadDest(botId, safeName) {
  const taken = new Set(
    getAttachments(botId)
      .filter((a) => a && a.kind === "file" && a.path)
      .map((a) => a.path)
  );
  let candidate = safeName;
  let dest = `/workspace/uploads/${candidate}`;
  if (!taken.has(dest)) return { name: candidate, destPath: dest };
  const dot = safeName.lastIndexOf(".");
  const stem = dot > 0 ? safeName.slice(0, dot) : safeName;
  const ext = dot > 0 ? safeName.slice(dot) : "";
  let n = 2;
  while (taken.has(dest)) {
    candidate = `${stem}-${n}${ext}`;
    dest = `/workspace/uploads/${candidate}`;
    n++;
  }
  return { name: candidate, destPath: dest };
}

async function attachGenericFiles(bot, files) {
  if (!bot || !files || !files.length) return;
  const pod = findPodForBot(bot.id) || selectedPod();
  if (!pod) {
    toast("No Pod context available", "error");
    return;
  }
  if (isPodLocked(pod)) {
    openUnlockPodModal(pod.id, () => void attachGenericFiles(bot, files));
    return;
  }

  let okCount = 0;
  for (const file of files) {
    const safeName = sanitizeUploadedFileName(file && file.name);
    const { name, destPath } = uniqueComposerUploadDest(bot.id, safeName);
    const chip = {
      kind: "file",
      name,
      path: destPath,
      size: Number(file && file.size) || 0,
      uploading: true,
      pct: 0,
      xhr: null,
    };
    const atts = getAttachments(bot.id);
    atts.push(chip);
    if (selectedBot() && selectedBot().id === bot.id) updateComposerAttachments(bot);

    let lastRender = 0;
    try {
      await new Promise((resolve, reject) => {
        const xhr = new XMLHttpRequest();
        chip.xhr = xhr;
        xhr.open("POST", `/api/pods/${encodeURIComponent(pod.id)}/workspace/upload?path=${encodeURIComponent(destPath)}`);
        xhr.withCredentials = true;
        xhr.setRequestHeader("Content-Type", "application/octet-stream");
        xhr.upload.onprogress = (ev) => {
          chip.pct = ev.lengthComputable ? Math.round((ev.loaded / Math.max(1, ev.total)) * 100) : -1;
          const now = Date.now();
          if (now - lastRender > 90 && selectedBot() && selectedBot().id === bot.id) {
            lastRender = now;
            updateComposerAttachments(bot);
          }
        };
        xhr.onload = () => {
          if (xhr.status >= 200 && xhr.status < 300) return resolve(xhr);
          let msg = `${xhr.status} ${xhr.statusText}`;
          try {
            const j = JSON.parse(xhr.responseText || "{}");
            if (j && (j.error || j.message)) msg = j.error || j.message;
          } catch {
            /* not JSON */
          }
          reject(new Error(msg));
        };
        xhr.onerror = () => reject(new Error("network error"));
        xhr.onabort = () => reject(new Error("__aborted__"));
        xhr.send(file);
      });
      chip.uploading = false;
      chip.pct = 100;
      chip.xhr = null;
      okCount++;
      if (selectedBot() && selectedBot().id === bot.id) updateComposerAttachments(bot);
    } catch (err) {
      chip.xhr = null;
      const cur = getAttachments(bot.id);
      const idx = cur.indexOf(chip);
      if (idx >= 0) cur.splice(idx, 1);
      if (selectedBot() && selectedBot().id === bot.id) updateComposerAttachments(bot);
      if (!err || err.message !== "__aborted__") {
        toast(`Failed to upload ${name}: ${(err && err.message) || err}`, "error");
      }
    }
  }

  if (okCount > 0) {
    const ws = getWsState(pod.id);
    await hydrateWorkspaceTree(pod.id, { force: true });
    if (ws.openDirs.has("/workspace/uploads")) {
      await ensureWorkspaceDir(pod.id, "/workspace/uploads");
      renderWorkspaceAfterMutation(pod.id);
    }
    toast(okCount === 1 ? "File uploaded & attached" : `${okCount} files uploaded & attached`, "ok");
  }
}

function interviewKickoff(topic) {
  return (
    "Before implementing, please interview me using the ask_questions tool (with multiple-choice options and an Other input) to clarify requirements, trade-offs, and design decisions for:\n\n" +
    topic
  );
}

// ---------------------------------------------------------------------------
// 6a. Whitelisted slash-command registry, parser, and composer autocomplete
// ---------------------------------------------------------------------------
// A "slash command" is matched ONLY when the trimmed composer text begins with
// "/" followed by an exact whitelisted command name and then either end-of-
// string or whitespace. Anything else starting with "/" (`/workspace/foo`,
// `/etc/hosts`, `/unknown`, `/taskfoo`, …) is an ordinary chat message and is
// passed straight through to the bot unchanged.

const SLASH_COMMANDS = [
  {
    name: "task",
    usage: "/task <description>",
    description: "Create a task from a prompt (bare /task opens the New Task form)",
    run: runTaskCommand,
  },
  {
    name: "interview",
    usage: "/interview <topic>",
    description: "Ask the bot to interview you before implementing",
    run: runInterviewCommand,
  },
];

const SLASH_CMD_RE = /^\/([a-z0-9_-]+)(?:\s+([\s\S]*))?$/i;

// Parse a composer value into a whitelisted slash command, or null when it is
// not a command (including arbitrary "/…" text that must pass through as chat).
function parseSlashCommand(text) {
  const raw = String(text ?? "");
  const trimmed = raw.trim();
  if (!trimmed.startsWith("/")) return null;
  const m = trimmed.match(SLASH_CMD_RE);
  if (!m) return null;
  const name = (m[1] || "").toLowerCase();
  const cmd = SLASH_COMMANDS.find((c) => c.name === name);
  if (!cmd) return null;
  return { cmd, name, args: (m[2] || "").trim(), raw, trimmed };
}

// Commands whose names share `prefix`, for the composer autocomplete popup.
// Only a single leading slash token (no whitespace yet) is ever considered.
function slashCommandCandidates(value) {
  const v = String(value ?? "");
  if (!v.startsWith("/") || /\s/.test(v)) return [];
  const prefix = v.slice(1).toLowerCase();
  return SLASH_COMMANDS.filter((c) => c.name.startsWith(prefix));
}

let slashTaskCreating = false;

async function runTaskCommand(args, ctx) {
  const { bot, pod, ta, rawText } = ctx;
  const current = bot || selectedBot();
  const parent = current && isTaskBot(current) ? findParentBot(current.id) : current;

  if (!parent) {
    toast("Select a bot to create a task", "warn");
    return { handled: true };
  }
  if (parent.archived) {
    toast("Parent bot is archived — restore it in Pod Settings → Bots first", "error");
    return { handled: true };
  }
  if (pod && isPodLocked(pod)) {
    // submitComposer already opens the unlock modal for a locked Pod; keep this
    // guard so we never fire a guaranteed 423.
    openUnlockPodModal(pod.id, () => submitComposer());
    return { handled: true };
  }
  // Never let a `/task` silently drop (and orphan) attachments queued for the
  // current thread. Ask the user to clear them or attach them in the new task.
  if (getAttachments(bot.id).length > 0) {
    toast("Remove pending attachments before running /task, or attach them inside the task thread.", "warn");
    return { handled: true };
  }

  const clearComposer = () => {
    ta.value = "";
    state.composerDrafts.delete(bot.id);
    persistComposerDrafts();
    autosize(ta);
    hideSlashAutocomplete();
  };

  // Bare "/task" opens the New Task form, same as the sidebar New Task action.
  if (!args) {
    clearComposer();
    openNewTaskModal(parent);
    return { handled: true };
  }

  if (slashTaskCreating) {
    toast("Task creation already in progress…", "warn");
    return { handled: true };
  }

  clearComposer();
  slashTaskCreating = true;
  try {
    const task = await createTaskForBot(parent.id, { description: args, prompt: args });
    toast("Task created", "ok");
    if (task && task.id) selectBot(task.id);
  } catch (e) {
    toast(e.message, "error");
    if (ta.value === "") {
      ta.value = rawText;
      state.composerDrafts.set(bot.id, rawText);
      persistComposerDrafts();
      autosize(ta);
    }
  } finally {
    slashTaskCreating = false;
  }
  return { handled: true };
}

async function runInterviewCommand(args, ctx) {
  // Preserve the existing /interview behavior: rewrite the message into the
  // interview kickoff prompt and let the normal send path post it.
  const raw = String((ctx && ctx.rawText) ?? "").trim();
  return { text: interviewKickoff(args || raw) };
}

// --- Composer slash-command autocomplete popup ------------------------------

const slashAC = { open: false, items: [], active: 0 };

function renderSlashAutocomplete(items, active) {
  return items
    .map(
      (c, i) => `
      <button type="button" class="slash-cmd-item ${i === active ? "active" : ""}" role="option" aria-selected="${i === active ? "true" : "false"}" data-slash-name="${escAttr(c.name)}">
        <span class="sc-line"><span class="sc-cmd">/${esc(c.name)}</span><span class="sc-usage">${esc(c.usage || "")}</span></span>
        <span class="sc-desc">${esc(c.description || "")}</span>
      </button>`
    )
    .join("");
}

function updateSlashAutocomplete(ta) {
  const pop = $("#slash-autocomplete");
  if (!pop) return;
  const items = slashCommandCandidates(ta.value);
  if (!items.length) {
    hideSlashAutocomplete();
    return;
  }
  if (slashAC.active >= items.length) slashAC.active = 0;
  slashAC.open = true;
  slashAC.items = items;
  pop.innerHTML = renderSlashAutocomplete(items, slashAC.active);
  pop.hidden = false;
}

function hideSlashAutocomplete() {
  slashAC.open = false;
  slashAC.items = [];
  slashAC.active = 0;
  const pop = $("#slash-autocomplete");
  if (pop) {
    pop.hidden = true;
    pop.innerHTML = "";
  }
}

function moveSlashSelection(delta) {
  if (!slashAC.open || !slashAC.items.length) return;
  const n = slashAC.items.length;
  slashAC.active = (slashAC.active + delta + n) % n;
  const pop = $("#slash-autocomplete");
  if (pop) {
    pop.innerHTML = renderSlashAutocomplete(slashAC.items, slashAC.active);
    const activeEl = pop.querySelector(".slash-cmd-item.active");
    if (activeEl && typeof activeEl.scrollIntoView === "function") {
      activeEl.scrollIntoView({ block: "nearest" });
    }
  }
}

function completeSlashCommand(name, ta, botId) {
  if (!name) return;
  ta.value = "/" + name + " ";
  hideSlashAutocomplete();
  state.composerDrafts.set(botId, ta.value);
  persistComposerDrafts();
  autosize(ta);
  ta.focus();
  try {
    ta.setSelectionRange(ta.value.length, ta.value.length);
  } catch {
    /* some input types do not support selection */
  }
}

function handleSlashAutocompleteKeydown(e, ta, botId) {
  if (e.isComposing) return false;
  if (!slashAC.open) return false;
  const items = slashCommandCandidates(ta.value);
  if (!items.length) {
    hideSlashAutocomplete();
    return false;
  }
  switch (e.key) {
    case "ArrowDown":
      e.preventDefault();
      moveSlashSelection(1);
      return true;
    case "ArrowUp":
      e.preventDefault();
      moveSlashSelection(-1);
      return true;
    case "Tab": {
      e.preventDefault();
      completeSlashCommand((items[slashAC.active] || items[0]).name, ta, botId);
      return true;
    }
    case "Enter": {
      if (e.shiftKey) return false;
      e.preventDefault();
      const parsed = parseSlashCommand(ta.value);
      if (parsed && parsed.args === "") {
        // Exact "/task" or "/interview" -> execute directly.
        submitComposer();
      } else {
        completeSlashCommand((items[slashAC.active] || items[0]).name, ta, botId);
      }
      return true;
    }
    case "Escape":
      e.preventDefault();
      hideSlashAutocomplete();
      return true;
    default:
      return false;
  }
}

function startInterview() {
  const bot = selectedBot();
  if (!bot) return;
  const ta = $("#composer-input");
  if (!ta) return;
  const text = (ta.value || "").trim();
  if (text) {
    ta.value = "";
    state.composerDrafts.delete(bot.id);
    persistComposerDrafts();
    autosize(ta);
    postMessage(bot.id, interviewKickoff(text));
  } else {
    ta.value = "/interview ";
    state.composerDrafts.set(bot.id, ta.value);
    persistComposerDrafts();
    ta.placeholder = "Type your project / task to interview about…";
    autosize(ta);
    ta.focus();
    ta.setSelectionRange(ta.value.length, ta.value.length);
  }
}

async function postMessage(botId, content) {
  try {
    await api(`/api/bots/${botId}/messages`, { method: "POST", body: { content } });
  } catch (e) {
    toast(e.message, "error");
    throw e;
  }
}

async function submitComposer() {
  const bot = selectedBot();
  const pod = selectedPod();
  if (!bot) return;
  const ta = $("#composer-input");
  if (!ta) return;
  const wasFocused = document.activeElement === ta;
  const rawText = ta.value;
  const atts = getAttachments(bot.id);

  if (!rawText.trim() && !atts.length) return;
  if (atts.some((a) => a && a.uploading)) {
    toast("Please wait for file upload to finish…");
    return;
  }
  if (pod && isPodLocked(pod)) {
    openUnlockPodModal(pod.id, () => submitComposer());
    return;
  }

  let text = rawText;
  const slash = parseSlashCommand(rawText);
  if (slash && typeof slash.cmd.run === "function") {
    const res = await slash.cmd.run(slash.args, { bot, pod, ta, rawText });
    if (!res || res.handled) return;
    if (res.text != null) text = res.text;
  }

  const imageAtts = atts.filter((a) => !a || a.kind !== "file");
  const fileAtts = atts.filter((a) => a && a.kind === "file");

  let caption = text.trim();
  if (!caption && imageAtts.length && !fileAtts.length) caption = "Attached sketch";
  if (!caption && !atts.length) return;

  const blocks = [];
  if (caption) blocks.push(caption);
  if (fileAtts.length) {
    blocks.push(
      fileAtts
        .map((f) => `Attached file: [${f.name}](${f.path}) (\`${f.path}\`, ${fmtBytes(f.size || 0)})`)
        .join("\n")
    );
  }
  for (const a of imageAtts) blocks.push(`![sketch](${a.url})`);
  const content = blocks.join("\n\n");

  ta.value = "";
  hideSlashAutocomplete();
  autosize(ta);
  state.composerDrafts.delete(bot.id);
  persistComposerDrafts();
  state.pendingAttachments.set(bot.id, []);
  updateComposerAttachments(bot);
  markBotRead(bot.id);
  unlockTtsAudioContext();

  // Optimistic "thinking" so the header/timeline flash immediately on Send,
  // without waiting for a server round-trip. Keeping prev.seq with optimistic:true
  // prevents an older /api/pods snapshot from clobbering it while any new turn
  // event (seq > prev.seq) supersedes it immediately.
  const prevBotState = state.botStates.get(bot.id);
  state.botStates.set(bot.id, {
    state: "thinking",
    current_activity: "",
    seq: prevBotState ? prevBotState.seq || 0 : 0,
    optimistic: true,
  });
  renderSidebar();
  updateThreadHead(bot);
  updateThreadBanner(bot, pod);
  updateThreadTimeline(bot, pod, { scroll: "bottom" });

  try {
    await postMessage(bot.id, content);
    if (ta && wasFocused) ta.focus();
  } catch (err) {
    // Restore on failure so the user never loses their draft.
    if (prevBotState) state.botStates.set(bot.id, prevBotState);
    else state.botStates.delete(bot.id);
    renderSidebar();
    updateThreadHead(bot);
    updateThreadBanner(bot, pod);
    updateThreadTimeline(bot, pod, { scroll: "bottom" });
    ta.value = rawText;
    state.composerDrafts.set(bot.id, rawText);
    persistComposerDrafts();
    state.pendingAttachments.set(bot.id, atts);
    updateComposerAttachments(bot);
    if (pod && /locked/i.test(String((err && err.message) || ""))) {
      pod.locked = true;
      if (pod.vm_status) pod.vm_status.locked = true;
      renderSidebar();
      updateThreadBanner(bot, pod);
      openUnlockPodModal(pod.id, () => submitComposer());
    }
  }
}

// ---------------------------------------------------------------------------
// 6b. Voice input (MediaRecorder + Web Audio live level meter)
// ---------------------------------------------------------------------------

const VOICE_MIME_CANDIDATES = [
  ["audio/webm;codecs=opus", ".webm"],
  ["audio/webm", ".webm"],
  ["audio/ogg;codecs=opus", ".ogg"],
  ["audio/mp4", ".m4a"],
  ["", ".webm"],
];

const voice = {
  state: "idle", // idle | requesting | recording | transcribing
  stream: null,
  recorder: null,
  chunks: [],
  mimeType: "",
  ext: ".webm",
  audioCtx: null,
  analyser: null,
  source: null,
  processorNode: null,
  silentGain: null,
  rafId: null,
  timerId: null,
  streamTimerId: null,
  startedAt: 0,
  target: null, // {kind:"composer", botId} | {kind:"interview-other", interviewId, qid} | {kind:"interview-notes", interviewId}
  cancelled: false,
  transcriptMode: "clean",
  language: "",
  // Live streaming dictation state
  sessionId: 0,
  pcmChunks: [], // []Float32Array, 16 kHz mono
  totalSamples: 0,
  windowStartSample: 0,
  lastSentSample: 0,
  speechSamplesInWindow: 0,
  lastSpeechAt: 0,
  committedText: "",
  partialText: "",
  inflight: false,
  inflightPromise: null,
  anchor: null, // {kind, findInput, start, end, needsSpace, botId}
  ptt: false, // true when current session was started via push-to-talk
  pttSource: null, // "space" | "volume" | "mic" | null
};

let pttSpaceHeld = false;
let pttVolumeHeld = false;
let pttMicHeld = false;
let suppressMicClickUntil = 0;
let twaMessagePort = null;
let twaNativeTtsAvailable = false;
let twaNativeLastMeta = null;
const twaNativeMetaByBot = new Map();

function useTwaNativeTts() {
  return Boolean(twaMessagePort && twaNativeTtsAvailable);
}

function sendTwaNativeTts(item) {
  if (!useTwaNativeTts() || !item || !item.text) return false;
  twaNativeLastMeta = item;
  if (item.botId) twaNativeMetaByBot.set(item.botId, item);
  try {
    twaMessagePort.postMessage(
      JSON.stringify({
        type: "tts-speak",
        text: item.text,
        voice: item.voice || "",
        botId: item.botId || "",
        botName: item.botName || item.label || "",
      }),
    );
    return true;
  } catch {
    return false;
  }
}

function stopTwaNativeTts() {
  if (!twaMessagePort) return;
  try {
    twaMessagePort.postMessage(JSON.stringify({ type: "tts-stop" }));
  } catch {
    /* ignore detached port */
  }
}

function handleTwaNativeTtsState(msg) {
  const speaking = Boolean(msg && msg.speaking);
  const botId = String((msg && msg.botId) || "");
  const text = String((msg && msg.text) || "");
  if (speaking) {
    const bot = botId ? findBot(botId) : null;
    const cached = (botId && twaNativeMetaByBot.get(botId)) || twaNativeLastMeta;
    const summaryText = text || (cached && cached.summary) || (cached && cached.text) || "";
    const item = {
      kind: (cached && cached.kind) || "direct",
      speechKey: (cached && cached.speechKey) || "",
      botId: (bot && bot.id) || botId || (cached && cached.botId) || "",
      podId: (bot && bot.pod_id) || (cached && cached.podId) || "",
      botName: (bot && (bot.display_name || bot.name)) || (cached && cached.botName) || "Ratchet",
      summary: summaryText,
      text: summaryText,
      headId: bot ? normalizeAvatarHead(bot.avatar_head) : (cached && cached.headId) || "",
      avatarConfig: (bot && bot.avatar_config) || (cached && cached.avatarConfig) || "",
    };
    // Build a fresh per-word timeline for the native utterance (no PCM energy
    // is available, so word reveal is driven by wall-clock elapsed time).
    if (!ttsPlayer.nativeSpeaking || ttsPlayer.currentSummary !== summaryText) {
      ttsPlayer.utteranceId = (ttsPlayer.utteranceId || 0) + 1;
      ttsPlayer.timeline = createSpeechTimeline(summaryText, ttsPlayer.utteranceId);
    }
    ttsPlayer.current = item;
    ttsPlayer.speaking = true;
    ttsPlayer.nativeSpeaking = true;
    ttsPlayer.currentLabel = item.botName;
    ttsPlayer.currentSummary = item.summary;
    ttsPlayer.speakingSince = Date.now();
    updateTtsSpeakingPill();
  } else if (ttsPlayer.nativeSpeaking) {
    if (ttsPlayer.current && ttsPlayer.current.botId && ttsPlayer.current.kind !== "preview" && ttsPlayer.current.kind !== "audition") {
      state.lastInterruptedCaptionByBot.delete(ttsPlayer.current.botId);
    }
    ttsPlayer.current = null;
    ttsPlayer.speaking = false;
    ttsPlayer.nativeSpeaking = false;
    ttsPlayer.currentLabel = "";
    ttsPlayer.currentSummary = "";
    ttsPlayer.timeline = null;
    updateTtsSpeakingPill();
  }
}

function syncTwaPttArm() {
  if (!twaMessagePort) return;
  const armed = Boolean(pushToTalkEnabled() && sttEnabled() && !document.hidden);
  try {
    twaMessagePort.postMessage(JSON.stringify({ type: "ptt-arm", armed }));
  } catch {
    /* ignore detached port */
  }
}

function handleTwaBridgeMessage(raw) {
  let msg = null;
  if (typeof raw === "string") {
    try {
      msg = JSON.parse(raw);
    } catch {
      return;
    }
  } else if (raw && typeof raw === "object") {
    msg = raw;
  }
  if (!msg || typeof msg.type !== "string") return;
  if (msg.type === "bridge-ready") {
    twaNativeTtsAvailable = Boolean(msg.nativeTts);
    syncTwaPttArm();
    return;
  }
  if (msg.type === "tts-state") {
    handleTwaNativeTtsState(msg);
    return;
  }
  if (msg.type === "ptt-start") {
    if (!pushToTalkEnabled() || !sttEnabled()) return;
    const bot = selectedBot();
    const pod = selectedPod();
    if (!bot || !pod || isPodLocked(pod)) return;
    closeComposerMenus();
    if (voice.state === "idle") {
      pttVolumeHeld = true;
      startVoice({ kind: "composer", botId: bot.id }, { ptt: true, pttSource: "volume" });
    }
    return;
  }
  if (msg.type === "ptt-stop") {
    const wasHeld = pttVolumeHeld;
    pttVolumeHeld = false;
    if ((wasHeld || voice.pttSource === "volume") && voice.ptt && (voice.state === "recording" || voice.state === "requesting")) {
      finishVoice(true);
    }
    return;
  }
  if (msg.type === "ptt-cancel") {
    pttVolumeHeld = false;
    if (voice.ptt && voice.pttSource === "volume" && (voice.state === "recording" || voice.state === "requesting")) {
      finishVoice(false);
    }
  }
}

function adoptTwaPort(port, initData) {
  if (!port) return;
  window.__ratchetTwaAdopted = true;
  twaMessagePort = port;
  port.onmessage = (portEvent) => handleTwaBridgeMessage(portEvent.data);
  if (typeof port.start === "function") port.start();
  if (initData) handleTwaBridgeMessage(initData);
  try {
    port.postMessage(JSON.stringify({ type: "bridge-ack" }));
  } catch {
    /* ignore */
  }
  syncTwaPttArm();
}

function setupTwaPttBridge() {
  if (window.__ratchetTwaPort) {
    const port = window.__ratchetTwaPort;
    const initData = window.__ratchetTwaInitData;
    window.__ratchetTwaPort = null;
    window.__ratchetTwaInitData = null;
    adoptTwaPort(port, initData);
  }
  window.addEventListener("message", (event) => {
    const port = event.ports && event.ports[0];
    if (!port) return;
    adoptTwaPort(port, event.data);
  });
}

function setupMicHoldToTalk() {
  const appEl = document.getElementById("app");
  if (!appEl) return;

  appEl.addEventListener("contextmenu", (e) => {
    if (e.target && typeof e.target.closest === "function" && e.target.closest("#voice-mic-btn")) {
      e.preventDefault();
    }
  });

  appEl.addEventListener("touchstart", (e) => {
    if (!pushToTalkEnabled() || !sttEnabled()) return;
    if (e.touches.length !== 1) return;
    const btn = e.target && typeof e.target.closest === "function" ? e.target.closest("#voice-mic-btn") : null;
    if (!btn || btn.disabled) return;
    if (voice.state !== "idle") return;
    const bot = selectedBot();
    const pod = selectedPod();
    if (!bot || !pod || isPodLocked(pod)) return;
    e.preventDefault();
    closeComposerMenus();
    pttMicHeld = true;
    btn.classList.add("ptt-holding");
    startVoice({ kind: "composer", botId: bot.id }, { ptt: true, pttSource: "mic" });
  }, { passive: false });

  const endMicHold = () => {
    if (!pttMicHeld) return;
    pttMicHeld = false;
    suppressMicClickUntil = Date.now() + 450;
    const btn = $("#voice-mic-btn");
    if (btn) btn.classList.remove("ptt-holding");
    if (voice.ptt && voice.pttSource === "mic" && (voice.state === "recording" || voice.state === "requesting")) {
      finishVoice(true);
    }
  };

  window.addEventListener("touchend", endMicHold, { passive: true });
  window.addEventListener("touchcancel", endMicHold, { passive: true });
}

function sttEnabled() {
  return !!(state.me && state.me.stt_enabled);
}

function voiceAutoSend() {
  return storageGet("ratchet.voiceAutoSend") === "on";
}
function setVoiceAutoSend(v) {
  storageSet("ratchet.voiceAutoSend", v ? "on" : "off");
}

function pushToTalkEnabled() {
  return storageGet("ratchet.pushToTalk") === "on";
}
function setPushToTalk(v) {
  storageSet("ratchet.pushToTalk", v ? "on" : "off");
  syncTwaPttArm();
  if (!v && voice.ptt && (voice.state === "recording" || voice.state === "requesting")) {
    pttSpaceHeld = false;
    pttVolumeHeld = false;
    pttMicHeld = false;
    finishVoice(false);
  }
}

function pickVoiceMime() {
  for (const [mime, ext] of VOICE_MIME_CANDIDATES) {
    if (!mime) return { mimeType: "", ext };
    if (typeof MediaRecorder !== "undefined" && MediaRecorder.isTypeSupported && MediaRecorder.isTypeSupported(mime)) {
      return { mimeType: mime, ext };
    }
  }
  return { mimeType: "", ext: ".webm" };
}

function fmtVoiceElapsed(ms) {
  const s = Math.floor(ms / 1000);
  const m = Math.floor(s / 60);
  return `${m}:${String(s % 60).padStart(2, "0")}`;
}

// Always release every microphone resource so the OS indicator turns off fast.
function stopVoiceStreams() {
  if (voice.stream) {
    voice.stream.getTracks().forEach((t) => t.stop());
    voice.stream = null;
  }
  if (voice.rafId) {
    cancelAnimationFrame(voice.rafId);
    voice.rafId = null;
  }
  if (voice.timerId) {
    clearInterval(voice.timerId);
    voice.timerId = null;
  }
  if (voice.streamTimerId) {
    clearInterval(voice.streamTimerId);
    voice.streamTimerId = null;
  }
  if (voice.processorNode) {
    try {
      voice.processorNode.disconnect();
    } catch {
      /* no-op */
    }
    voice.processorNode.onaudioprocess = null;
    voice.processorNode = null;
  }
  if (voice.silentGain) {
    try {
      voice.silentGain.disconnect();
    } catch {
      /* no-op */
    }
    voice.silentGain = null;
  }
  if (voice.audioCtx) {
    try {
      voice.audioCtx.close();
    } catch {
      /* no-op */
    }
    voice.audioCtx = null;
  }
  voice.analyser = null;
  voice.source = null;
}

function voiceReset() {
  stopVoiceStreams();
  voice.chunks = [];
  voice.recorder = null;
  voice.pcmChunks = [];
  voice.totalSamples = 0;
  voice.windowStartSample = 0;
  voice.lastSentSample = 0;
  voice.speechSamplesInWindow = 0;
  voice.lastSpeechAt = 0;
  voice.committedText = "";
  voice.partialText = "";
  voice.inflight = false;
  voice.inflightPromise = null;
  voice.anchor = null;
  voice.state = "idle";
  voice.target = null;
  voice.cancelled = false;
  voice.ptt = false;
  voice.pttSource = null;
  renderVoiceUI();
}

function renderVoiceBar() {
  if (voice.state === "recording") {
    const doneLabel = voiceAutoSend() ? "Transcribe & Send" : "🎙 Done";
    let pttHint = "";
    if (voice.ptt) {
      const releaseTarget =
        voice.pttSource === "volume" ? "Volume" : voice.pttSource === "mic" ? "mic" : "Space";
      pttHint = `<span class="voice-ptt-hint">${voiceAutoSend() ? `Release ${releaseTarget} to send` : `Release ${releaseTarget} when done`}</span>`;
    }
    const bars = Array.from({ length: 16 }, () => '<span class="voice-bar"></span>').join("");
    return `
      <div class="voice-bar-card recording">
        <span class="voice-rec-dot"></span>
        <span class="voice-elapsed" id="voice-elapsed">0:00</span>
        ${pttHint}
        <div class="voice-meter">${bars}</div>
        <button type="button" class="btn ghost small" data-action="voice-cancel">Cancel</button>
        <button type="button" class="btn primary small" data-action="voice-done">${doneLabel}</button>
      </div>`;
  }
  if (voice.state === "transcribing") {
    return `<div class="voice-bar-card transcribing"><span class="spinner"></span><span>Transcribing voice…</span></div>`;
  }
  if (voice.state === "requesting") {
    return `<div class="voice-bar-card requesting"><span class="spinner"></span><span>Requesting microphone…</span></div>`;
  }
  return "";
}

function updateVoiceMicButton() {
  const btn = $("#voice-mic-btn");
  if (!btn) return;
  const on = sttEnabled();
  btn.classList.toggle("stt-disabled", !on);
  btn.classList.toggle("recording", voice.state === "recording");
  btn.classList.toggle("transcribing", voice.state === "transcribing");
  btn.classList.toggle("requesting", voice.state === "requesting");
  btn.classList.toggle("ptt-holding", pttMicHeld);
  btn.disabled = voice.state === "transcribing" || (voice.state === "requesting" && !pttMicHeld);
  btn.textContent = voice.state === "recording" ? "⏹" : "🎙";
  const title = voiceMicTitle();
  btn.title = title;
  btn.setAttribute("aria-label", title);
}

function renderVoiceUI() {
  const slot = $("#voice-bar-slot");
  if (slot) slot.innerHTML = renderVoiceBar();
  updateVoiceMicButton();
}

function updateVoiceAutoSendButton() {
  const on = voiceAutoSend();
  $$(".voice-auto").forEach((b) => {
    b.classList.toggle("active", on);
    b.setAttribute("aria-checked", on ? "true" : "false");
  });
  updateInputSettingsButton();
}

function updatePushToTalkButton() {
  const on = pushToTalkEnabled();
  $$(".voice-ptt").forEach((b) => {
    b.classList.toggle("active", on);
    b.setAttribute("aria-checked", on ? "true" : "false");
  });
  updateInputSettingsButton();
  updateVoiceMicButton();
}

function toggleVoice(target) {
  if (Date.now() < suppressMicClickUntil) return;
  if (voice.state === "recording") {
    pttSpaceHeld = false;
    pttVolumeHeld = false;
    pttMicHeld = false;
    finishVoice(true);
    return;
  }
  if (voice.state === "transcribing" || voice.state === "requesting") return;
  const bot = selectedBot();
  if (!bot) return;
  startVoice(target || { kind: "composer", botId: bot.id });
}

async function startVoice(target, opts = {}) {
  if (!sttEnabled()) {
    toast("Voice transcription is not configured — run 'just transcribe-up' and set RATCHET_STT_BASE_URL", "error");
    return;
  }
  if (!(navigator.mediaDevices && navigator.mediaDevices.getUserMedia)) {
    toast("Microphone access requires HTTPS or localhost", "error");
    return;
  }
  if (ttsPlayer.speaking) {
    stopTtsPlayback();
  }
  voice.ptt = Boolean(opts.ptt);
  voice.pttSource = opts.ptt ? (opts.pttSource || "space") : null;
  voice.target = target;
  voice.chunks = [];
  voice.pcmChunks = [];
  voice.totalSamples = 0;
  voice.windowStartSample = 0;
  voice.lastSentSample = 0;
  voice.speechSamplesInWindow = 0;
  voice.lastSpeechAt = 0;
  voice.committedText = "";
  voice.partialText = "";
  voice.inflight = false;
  voice.inflightPromise = null;
  voice.sessionId += 1;
  voice.cancelled = false;
  voice.state = "requesting";
  setupVoiceAnchor(target);
  renderVoiceUI();

  let stream;
  try {
    stream = await navigator.mediaDevices.getUserMedia({
      audio: { echoCancellation: true, noiseSuppression: true, autoGainControl: true },
    });
  } catch {
    voiceReset();
    toast("Microphone access was denied or is unavailable", "error");
    return;
  }
  if (voice.cancelled) {
    stream.getTracks().forEach((t) => t.stop());
    voiceReset();
    return;
  }
  voice.stream = stream;

  const { mimeType, ext } = pickVoiceMime();
  voice.mimeType = mimeType;
  voice.ext = ext;

  let rec;
  try {
    rec = mimeType ? new MediaRecorder(stream, { mimeType }) : new MediaRecorder(stream);
  } catch {
    voiceReset();
    toast("This browser could not start a voice recorder", "error");
    return;
  }
  voice.recorder = rec;
  rec.ondataavailable = (e) => {
    if (e.data && e.data.size) voice.chunks.push(e.data);
  };

  try {
    voice.audioCtx = new (window.AudioContext || window.webkitAudioContext)();
    voice.analyser = voice.audioCtx.createAnalyser();
    voice.analyser.fftSize = 256;
    voice.source = voice.audioCtx.createMediaStreamSource(stream);
    voice.source.connect(voice.analyser);
    // Capture 16 kHz mono PCM via a ScriptProcessor routed through a silent
    // GainNode so every browser pumps onaudioprocess without speaker feedback.
    voice.processorNode = voice.audioCtx.createScriptProcessor(4096, 1, 1);
    voice.processorNode.onaudioprocess = onAudioProcess;
    voice.silentGain = voice.audioCtx.createGain();
    voice.silentGain.gain.value = 0;
    voice.source.connect(voice.processorNode);
    voice.processorNode.connect(voice.silentGain);
    voice.silentGain.connect(voice.audioCtx.destination);
  } catch {
    voice.audioCtx = null;
    voice.analyser = null;
    voice.source = null;
    voice.processorNode = null;
    voice.silentGain = null;
  }

  try {
    rec.start(250);
  } catch {
    voiceReset();
    toast("Could not start recording", "error");
    return;
  }

  voice.startedAt = Date.now();
  voice.state = "recording";
  renderVoiceUI();
  startVoiceTimer();
  startVoiceMeter();
  voice.streamTimerId = setInterval(voiceStreamTick, 750);
}

async function finishVoice(transcribe) {
  if (voice.state === "requesting") {
    // getUserMedia is still pending: flag the cancel and let it clean up on resolve.
    voice.cancelled = true;
    return;
  }
  if (voice.state !== "recording") return;

  if (!transcribe) {
    // Cancel: invalidate in-flight requests, tear down, remove any live preview.
    voice.cancelled = true;
    voice.sessionId += 1;
    if (voice.recorder && voice.recorder.state !== "inactive") {
      try {
        voice.recorder.stop();
      } catch {
        /* no-op */
      }
    }
    stopVoiceStreams();
    applyLiveVoiceText("");
    voiceReset();
    return;
  }

  // Done: stop capture, finish the streaming transcript, fall back to blob if needed.
  const rec = voice.recorder;
  voice.cancelled = false;
  voice.state = "transcribing";
  renderVoiceUI();

  // Grab the MediaRecorder blob (fallback when no PCM was captured).
  const blobPromise = new Promise((resolve) => {
    const make = () => new Blob(voice.chunks, { type: voice.mimeType || "audio/webm" });
    if (!rec || rec.state === "inactive") {
      resolve(make());
      return;
    }
    rec.onstop = () => resolve(make());
    try {
      rec.stop();
    } catch {
      resolve(make());
    }
  });

  stopVoiceStreams();

  if (voice.inflightPromise) {
    try {
      await voice.inflightPromise;
    } catch {
      /* no-op */
    }
  }

  const target = voice.target;
  if (voice.totalSamples > 0) {
    let finalText = "";
    const remaining = voice.totalSamples - voice.windowStartSample;
    if (remaining >= 3200 && voice.speechSamplesInWindow >= 1600) {
      try {
        const blob = encodeWAV16k(voice.windowStartSample, voice.totalSamples);
        let language = voice.language;
        if (!language && remaining < 72000) language = shortClipLanguage();
        const text = await postTranscribe(blob, "speech.wav", language, voice.transcriptMode);
        const t = String(text || "").trim();
        if (t) voice.committedText = [voice.committedText, t].filter(Boolean).join(" ");
        voice.partialText = "";
      } catch {
        /* fall back to committed + partial */
      }
    }
    finalText = [voice.committedText, voice.partialText].filter(Boolean).join(" ").trim();
    applyLiveVoiceText(finalText || "");
    if (!finalText) toast("No speech detected");
    else if (voiceAutoSend() && target && target.kind === "composer") submitComposer();
    voiceReset();
  } else {
    // No PCM captured (Web Audio unavailable): use the MediaRecorder blob.
    try {
      const blob = await blobPromise;
      const text = await transcribeBlob(blob, voice.ext);
      voiceReset();
      if (text) handleTranscribedText(text, target);
    } catch (e) {
      voiceReset();
      toast(e.message, "error");
    }
  }
}

function setupVoiceAnchor(target) {
  const kind = (target && target.kind) || "composer";
  let findInput;
  if (kind === "interview-other") {
    findInput = () => document.querySelector(`[data-other-input="${target.qid}"]`);
  } else if (kind === "interview-notes") {
    findInput = () => document.querySelector("[data-notes-input]");
  } else {
    findInput = () => $("#composer-input");
  }
  const input = findInput();
  const start = input ? (input.selectionStart ?? input.value.length) : 0;
  const end = input ? (input.selectionEnd ?? input.value.length) : 0;
  const before = input ? input.value.slice(0, start) : "";
  voice.anchor = {
    kind,
    findInput,
    start,
    end,
    needsSpace: start > 0 && !/\s$/.test(before),
    botId: (target && target.botId) || (selectedBot() && selectedBot().id),
  };
}

function applyLiveVoiceText(liveText) {
  const a = voice.anchor;
  if (!a) return;
  const input = a.findInput ? a.findInput() : null;
  if (!input) return;
  const insert = liveText ? (a.needsSpace ? " " + liveText : liveText) : "";
  const before = input.value.slice(0, a.start);
  const after = input.value.slice(a.end);
  input.value = before + insert + after;
  a.end = a.start + insert.length;
  try {
    input.setSelectionRange(a.end, a.end);
  } catch {
    /* no-op for non-text inputs */
  }
  if (a.kind === "composer" && a.botId) {
    state.composerDrafts.set(a.botId, input.value);
    persistComposerDrafts();
  } else input.dispatchEvent(new Event("input", { bubbles: true }));
  if (input.tagName === "TEXTAREA") autosize(input);
}

function downsampleTo16k(input, sampleRate) {
  const ratio = (sampleRate || 48000) / 16000;
  if (ratio <= 1) return input;
  const outLen = Math.floor(input.length / ratio);
  const out = new Float32Array(outLen);
  for (let i = 0; i < outLen; i++) {
    const src = i * ratio;
    const i0 = Math.floor(src);
    const i1 = Math.min(i0 + 1, input.length - 1);
    const frac = src - i0;
    out[i] = input[i0] * (1 - frac) + input[i1] * frac;
  }
  return out;
}

function onAudioProcess(e) {
  if (voice.state !== "recording") return;
  const input = e.inputBuffer.getChannelData(0);
  if (!input || !input.length) return;
  const sampleRate = voice.audioCtx ? voice.audioCtx.sampleRate : 48000;
  const down = downsampleTo16k(input, sampleRate);
  voice.pcmChunks.push(down);
  voice.totalSamples += down.length;
  let sum = 0;
  for (let i = 0; i < down.length; i++) sum += down[i] * down[i];
  const rms = Math.sqrt(sum / down.length);
  if (rms > 0.012) {
    voice.lastSpeechAt = Date.now();
    voice.speechSamplesInWindow += down.length;
  }
}

function encodeWAV16k(startIdx, endIdx) {
  const length = Math.max(0, endIdx - startIdx);
  const buffer = new ArrayBuffer(44 + length * 2);
  const view = new DataView(buffer);
  const writeStr = (off, s) => {
    for (let i = 0; i < s.length; i++) view.setUint8(off + i, s.charCodeAt(i));
  };
  writeStr(0, "RIFF");
  view.setUint32(4, 36 + length * 2, true);
  writeStr(8, "WAVE");
  writeStr(12, "fmt ");
  view.setUint32(16, 16, true);
  view.setUint16(20, 1, true); // PCM
  view.setUint16(22, 1, true); // mono
  view.setUint32(24, 16000, true);
  view.setUint32(28, 32000, true); // byte rate = 16000 * 2
  view.setUint16(32, 2, true); // block align
  view.setUint16(34, 16, true); // bits per sample
  writeStr(36, "data");
  view.setUint32(40, length * 2, true);
  let off = 44;
  let cursor = 0;
  for (const chunk of voice.pcmChunks) {
    const chunkEnd = cursor + chunk.length;
    if (chunkEnd <= startIdx) {
      cursor = chunkEnd;
      continue;
    }
    if (cursor >= endIdx) break;
    const from = Math.max(0, startIdx - cursor);
    const to = Math.min(chunk.length, endIdx - cursor);
    for (let j = from; j < to; j++) {
      const s = Math.max(-1, Math.min(1, chunk[j]));
      view.setInt16(off, s < 0 ? s * 0x8000 : s * 0x7fff, true);
      off += 2;
    }
    cursor = chunkEnd;
  }
  return new Blob([buffer], { type: "audio/wav" });
}

function shortClipLanguage() {
  const navLang = ((navigator.language || "en").split("-")[0] || "").toLowerCase();
  const supported = ["ar", "de", "el", "en", "es", "fr", "it", "ja", "ko", "nl", "pl", "pt", "vi", "zh"];
  return supported.includes(navLang) ? navLang : "";
}

function voiceStreamTick() {
  if (voice.state !== "recording" || voice.inflight) return;
  const winLen = voice.totalSamples - voice.windowStartSample;
  const newSamples = voice.totalSamples - voice.lastSentSample;
  if (winLen < 8000 || newSamples < 4000 || voice.speechSamplesInWindow < 2400) return;

  const shouldCommit = (winLen >= 48000 && Date.now() - voice.lastSpeechAt >= 900) || winLen >= 352000;
  const reqStart = voice.windowStartSample;
  const reqEnd = voice.totalSamples;
  const sess = voice.sessionId;

  let language = voice.language;
  if (!language && reqEnd - reqStart < 72000) language = shortClipLanguage();

  voice.inflight = true;
  voice.inflightPromise = (async () => {
    try {
      const blob = encodeWAV16k(reqStart, reqEnd);
      const text = await postTranscribe(blob, "speech.wav", language, voice.transcriptMode);
      if (voice.sessionId !== sess || voice.cancelled) return;
      const trimmed = String(text || "").trim();
      if (shouldCommit && voice.windowStartSample === reqStart) {
        if (trimmed) voice.committedText = [voice.committedText, trimmed].filter(Boolean).join(" ");
        voice.partialText = "";
        voice.windowStartSample = reqEnd;
        voice.speechSamplesInWindow = 0;
      } else if (voice.windowStartSample === reqStart) {
        voice.partialText = trimmed;
      }
      applyLiveVoiceText([voice.committedText, voice.partialText].filter(Boolean).join(" ").trim());
    } catch {
      /* live partial failures are silent; final Done retries the remainder */
    } finally {
      voice.inflight = false;
      voice.inflightPromise = null;
      voice.lastSentSample = reqEnd;
    }
  })();
}

async function postTranscribe(blob, filename, language, mode) {
  const fd = new FormData();
  fd.append("file", blob, filename);
  fd.append("transcript_mode", mode || "clean");
  if (language) fd.append("language", language);
  // Do NOT set a manual Content-Type header — the browser adds the multipart boundary.
  const res = await fetch("/api/transcribe", { method: "POST", body: fd });
  if (!res.ok) {
    if (res.status === 401) {
      markSessionExpired();
    }
    let msg = `${res.status} ${res.statusText}`;
    try {
      const j = await res.json();
      if (j && (j.error || j.message)) msg = j.error || j.message;
    } catch {
      /* not json */
    }
    throw new Error(msg);
  }
  const data = await res.json();
  return data && data.text ? String(data.text) : "";
}

async function transcribeBlob(blob, ext) {
  return postTranscribe(blob, `voice${ext}`, voice.language, voice.transcriptMode);
}

function startVoiceTimer() {
  const update = () => {
    const el = $("#voice-elapsed");
    if (el) el.textContent = fmtVoiceElapsed(Date.now() - voice.startedAt);
  };
  update();
  voice.timerId = setInterval(update, 250);
}

function startVoiceMeter() {
  if (!voice.analyser) return;
  const bars = $$(".voice-bar");
  const data = new Uint8Array(voice.analyser.frequencyBinCount);
  const tick = () => {
    if (!voice.analyser || voice.state !== "recording") return;
    voice.analyser.getByteFrequencyData(data);
    const n = bars.length;
    for (let i = 0; i < n; i++) {
      const idx = Math.floor((i / n) * data.length);
      const h = Math.max(8, Math.round((data[idx] / 255) * 100));
      bars[i].style.height = `${h}%`;
    }
    voice.rafId = requestAnimationFrame(tick);
  };
  voice.rafId = requestAnimationFrame(tick);
}

function insertAtCursor(input, text) {
  const start = input.selectionStart ?? input.value.length;
  const end = input.selectionEnd ?? input.value.length;
  const before = input.value.slice(0, start);
  const after = input.value.slice(end);
  const insert = before && !/\s$/.test(before) ? " " + text : text;
  input.value = before + insert + after;
  const caret = start + insert.length;
  input.setSelectionRange(caret, caret);
}

function insertIntoInterviewOther(text, interviewId, qid) {
  const input = document.querySelector(`[data-other-input="${qid}"]`);
  if (!input) return;
  const cur = input.value;
  const insert = cur && !/\s$/.test(cur) ? " " + text : text;
  input.value = cur + insert;
  input.dispatchEvent(new Event("input", { bubbles: true }));
  input.focus();
  input.setSelectionRange(input.value.length, input.value.length);
}

function insertIntoInterviewNotes(text, interviewId) {
  const ta = document.querySelector("[data-notes-input]");
  if (!ta) return;
  const cur = ta.value;
  const insert = cur && !/\s$/.test(cur) ? " " + text : text;
  ta.value = cur + insert;
  ta.dispatchEvent(new Event("input", { bubbles: true }));
  ta.focus();
  ta.setSelectionRange(ta.value.length, ta.value.length);
}

function handleTranscribedText(text, target) {
  const t = String(text || "").trim();
  if (!t) {
    toast("No speech detected");
    return;
  }
  const auto = voiceAutoSend();
  if (target && target.kind === "interview-other") {
    insertIntoInterviewOther(t, target.interviewId, target.qid);
    return;
  }
  if (target && target.kind === "interview-notes") {
    insertIntoInterviewNotes(t, target.interviewId);
    return;
  }
  const botId = (target && target.botId) || (selectedBot() && selectedBot().id);
  if (!botId) return;
  const isCurrent = state.selectedBotId === botId;
  const ta = isCurrent ? $("#composer-input") : null;
  if (ta) {
    insertAtCursor(ta, t);
    state.composerDrafts.set(botId, ta.value);
    persistComposerDrafts();
    autosize(ta);
    if (!isMobileDrawerViewport()) ta.focus();
    if (auto) submitComposer();
  } else {
    // The bot was switched mid-transcription: preserve the text in its draft.
    const cur = state.composerDrafts.get(botId) || "";
    state.composerDrafts.set(botId, cur && !/\s$/.test(cur) ? cur + " " + t : cur + t);
    persistComposerDrafts();
  }
}

window.addEventListener("beforeunload", () => {
  if (voice.stream) voice.stream.getTracks().forEach((t) => t.stop());
});

// ---------------------------------------------------------------------------
// 7. Drawing & annotation studio (pure HTML5 canvas)
// ---------------------------------------------------------------------------

const DRAW_W = 960;
const DRAW_H = 600;

const draw = {
  canvas: null,
  ctx: null,
  base: null,
  baseCtx: null,
  stroke: null,
  strokeCtx: null,
  tool: "pen",
  color: "#f8fafc",
  width: 3,
  bg: "dark",
  showGrid: true,
  text: "",
  actions: [],
  undone: [],
  active: null,
  image: null,
};

function openDrawStudio(opts = {}) {
  stopPodTopPolling();
  draw.tool = "pen";
  draw.color = "#f8fafc";
  draw.width = 3;
  draw.bg = "dark";
  draw.showGrid = true;
  draw.text = "";
  draw.actions = [];
  draw.undone = [];
  draw.active = null;
  draw.image = null;

  const root = $("#modal-root");
  if (isNarrowWorkspace()) pushMobileBackLayer("modal");
  root.innerHTML = `
    <div class="draw-backdrop">
      <div class="modal draw-modal" role="dialog" aria-modal="true">
        <div class="modal-head"><h2>Draw &amp; Annotate Studio</h2><button class="icon-btn" data-action="close-modal" aria-label="Close">×</button></div>
        <div class="draw-toolbar">${renderDrawToolbar()}</div>
        <div class="draw-stage"><canvas id="draw-canvas" width="${DRAW_W}" height="${DRAW_H}"></canvas></div>
        <div class="draw-foot">
          <input type="text" id="draw-text-input" class="draw-text-input" placeholder="Text to stamp (with Text tool)…" />
          <div class="draw-foot-right">
            <button type="button" class="btn ghost small" data-action="draw-load-image">🖼 Load Image</button>
            <input type="file" id="draw-file" accept="image/*" hidden />
            <button type="button" class="btn ghost small" data-action="draw-undo" title="Ctrl+Z">Undo</button>
            <button type="button" class="btn ghost small" data-action="draw-redo" title="Ctrl+Y">Redo</button>
            <button type="button" class="btn ghost small" data-action="draw-clear">Clear</button>
            <button type="button" class="btn ghost small" data-action="draw-download">Download PNG</button>
            <button type="button" class="btn primary" data-action="draw-attach">Attach to Message</button>
          </div>
        </div>
      </div>
    </div>`;

  const backdrop = root.querySelector(".draw-backdrop");
  backdrop.addEventListener("click", (e) => {
    if (e.target === backdrop) closeModal();
  });

  draw.canvas = $("#draw-canvas");
  draw.ctx = draw.canvas.getContext("2d");
  draw.base = document.createElement("canvas");
  draw.base.width = DRAW_W;
  draw.base.height = DRAW_H;
  draw.baseCtx = draw.base.getContext("2d");
  draw.stroke = document.createElement("canvas");
  draw.stroke.width = DRAW_W;
  draw.stroke.height = DRAW_H;
  draw.strokeCtx = draw.stroke.getContext("2d");

  drawPaintBase();
  drawRender();

  const fileInput = $("#draw-file");
  fileInput.addEventListener("change", () => {
    const f = fileInput.files && fileInput.files[0];
    if (f) drawLoadImageFile(f);
    fileInput.value = "";
  });
  const textInput = $("#draw-text-input");
  textInput.addEventListener("input", () => {
    draw.text = textInput.value;
  });
  const colorPicker = $("#draw-color-picker");
  colorPicker.addEventListener("input", () => {
    draw.color = colorPicker.value;
    updateDrawColorActive();
  });

  draw.canvas.addEventListener("pointerdown", drawPointerDown);
  draw.canvas.addEventListener("pointermove", drawPointerMove);
  draw.canvas.addEventListener("pointerup", drawPointerUp);
  draw.canvas.addEventListener("pointerleave", drawPointerUp);

  if (opts.imageSrc) drawLoadImage(opts.imageSrc);
}

function renderDrawToolbar() {
  const tools = DRAW_TOOLS.map(
    (t) => `<button type="button" class="draw-tool ${t.id === draw.tool ? "active" : ""}" data-action="draw-tool" data-tool="${t.id}" title="${t.label}">${t.icon}<span>${t.label}</span></button>`
  ).join("");
  const colors = DRAW_COLORS.map(
    (c) => `<button type="button" class="draw-swatch ${c === draw.color ? "active" : ""}" data-action="draw-color" data-color="${c}" style="background:${c}" title="${c}"></button>`
  ).join("");
  const widths = DRAW_WIDTHS.map(
    (w) => `<button type="button" class="draw-width ${w.v === draw.width ? "active" : ""}" data-action="draw-width" data-width="${w.v}" title="${w.label}">${w.label}</button>`
  ).join("");
  const bgs = DRAW_BGS.map(
    (b) => `<button type="button" class="draw-bg ${b.id === draw.bg ? "active" : ""}" data-action="draw-bg" data-bg="${b.id}">${b.label}</button>`
  ).join("");
  return `
    <div class="draw-tools">${tools}</div>
    <div class="draw-divider"></div>
    <div class="draw-colors">${colors}<label class="draw-color-picker"><input type="color" id="draw-color-picker" value="${draw.color}"></label></div>
    <div class="draw-divider"></div>
    <div class="draw-widths">${widths}</div>
    <div class="draw-divider"></div>
    <div class="draw-bgs">${bgs}</div>
    <button type="button" class="draw-bg draw-grid ${draw.showGrid ? "active" : ""}" data-action="draw-grid" title="Toggle blueprint grid (screen-only guide)">⊞ Grid</button>`;
}

function drawPaintBase() {
  const c = draw.baseCtx;
  c.clearRect(0, 0, DRAW_W, DRAW_H);
  // The base layer holds ONLY the clean solid background + any loaded image.
  // The blueprint grid is a screen-only guide (drawn in drawRender), so it is
  // never baked into exported/attached PNGs.
  if (draw.bg === "white") {
    c.fillStyle = "#ffffff";
    c.fillRect(0, 0, DRAW_W, DRAW_H);
  } else if (draw.bg === "slate") {
    c.fillStyle = "#1c2332";
    c.fillRect(0, 0, DRAW_W, DRAW_H);
  } else {
    c.fillStyle = "#10141d";
    c.fillRect(0, 0, DRAW_W, DRAW_H);
  }
  if (draw.image) drawFitImageToBase();
}

function drawGrid(c) {
  c.save();
  c.strokeStyle = "rgba(139,152,171,0.12)";
  c.lineWidth = 1;
  const step = 32;
  for (let x = step; x < DRAW_W; x += step) {
    c.beginPath();
    c.moveTo(x, 0);
    c.lineTo(x, DRAW_H);
    c.stroke();
  }
  for (let y = step; y < DRAW_H; y += step) {
    c.beginPath();
    c.moveTo(0, y);
    c.lineTo(DRAW_W, y);
    c.stroke();
  }
  c.restore();
}

function drawFitImageToBase() {
  const img = draw.image;
  if (!img) return;
  const iw = img.naturalWidth || img.width || 1;
  const ih = img.naturalHeight || img.height || 1;
  const pad = 24;
  const scale = Math.min((DRAW_W - pad * 2) / iw, (DRAW_H - pad * 2) / ih);
  const dw = iw * scale;
  const dh = ih * scale;
  draw.baseCtx.drawImage(img, (DRAW_W - dw) / 2, (DRAW_H - dh) / 2, dw, dh);
}

function drawRender() {
  draw.ctx.clearRect(0, 0, DRAW_W, DRAW_H);
  draw.ctx.drawImage(draw.base, 0, 0);
  if (draw.showGrid && draw.bg === "dark") drawGrid(draw.ctx);
  draw.ctx.drawImage(draw.stroke, 0, 0);
}

// Composites base + strokes (no screen-only grid) for clean PNG export.
function exportDrawCanvas() {
  const out = document.createElement("canvas");
  out.width = DRAW_W;
  out.height = DRAW_H;
  const ctx = out.getContext("2d");
  ctx.drawImage(draw.base, 0, 0);
  ctx.drawImage(draw.stroke, 0, 0);
  return out.toDataURL("image/png");
}

function drawRebuildStrokes() {
  const c = draw.strokeCtx;
  c.clearRect(0, 0, DRAW_W, DRAW_H);
  for (const a of draw.actions) drawApply(c, a);
  if (draw.active) drawApply(c, draw.active);
}

function drawApply(c, a) {
  c.save();
  if (a.type === "pen" || a.type === "highlighter" || a.type === "eraser") {
    c.lineCap = "round";
    c.lineJoin = "round";
    if (a.type === "eraser") {
      c.globalCompositeOperation = "destination-out";
      c.strokeStyle = "rgba(0,0,0,1)";
      c.fillStyle = "rgba(0,0,0,1)";
      c.lineWidth = a.width * 4;
    } else {
      c.globalCompositeOperation = "source-over";
      c.globalAlpha = a.type === "highlighter" ? 0.35 : 1;
      c.strokeStyle = a.color;
      c.fillStyle = a.color;
      c.lineWidth = a.type === "highlighter" ? a.width * 3 : a.width;
    }
    if (a.points.length === 1) {
      c.beginPath();
      c.arc(a.points[0].x, a.points[0].y, c.lineWidth / 2, 0, Math.PI * 2);
      c.fill();
    } else {
      c.beginPath();
      c.moveTo(a.points[0].x, a.points[0].y);
      for (let i = 1; i < a.points.length; i++) c.lineTo(a.points[i].x, a.points[i].y);
      c.stroke();
    }
  } else if (a.type === "line" || a.type === "arrow" || a.type === "rect" || a.type === "ellipse") {
    c.strokeStyle = a.color;
    c.fillStyle = a.color;
    c.lineWidth = a.width;
    c.lineCap = "round";
    c.lineJoin = "round";
    const x0 = a.x0;
    const y0 = a.y0;
    const x1 = a.x1;
    const y1 = a.y1;
    if (a.type === "line") {
      c.beginPath();
      c.moveTo(x0, y0);
      c.lineTo(x1, y1);
      c.stroke();
    } else if (a.type === "arrow") {
      drawArrow(c, x0, y0, x1, y1);
    } else if (a.type === "rect") {
      c.strokeRect(Math.min(x0, x1), Math.min(y0, y1), Math.abs(x1 - x0), Math.abs(y1 - y0));
    } else {
      c.beginPath();
      c.ellipse((x0 + x1) / 2, (y0 + y1) / 2, Math.abs(x1 - x0) / 2, Math.abs(y1 - y0) / 2, 0, 0, Math.PI * 2);
      c.stroke();
    }
  } else if (a.type === "text") {
    c.fillStyle = a.color;
    c.font = `600 ${a.size}px -apple-system, "Segoe UI", Roboto, sans-serif`;
    c.textBaseline = "top";
    const lines = String(a.text).split("\n");
    lines.forEach((ln, i) => c.fillText(ln, a.x, a.y + i * a.size * 1.25));
  }
  c.restore();
}

function drawArrow(c, x0, y0, x1, y1) {
  const head = Math.max(10, c.lineWidth * 3);
  const ang = Math.atan2(y1 - y0, x1 - x0);
  c.beginPath();
  c.moveTo(x0, y0);
  c.lineTo(x1, y1);
  c.stroke();
  c.beginPath();
  c.moveTo(x1, y1);
  c.lineTo(x1 - head * Math.cos(ang - Math.PI / 6), y1 - head * Math.sin(ang - Math.PI / 6));
  c.lineTo(x1 - head * Math.cos(ang + Math.PI / 6), y1 - head * Math.sin(ang + Math.PI / 6));
  c.closePath();
  c.fill();
}

function canvasPos(e) {
  const rect = draw.canvas.getBoundingClientRect();
  return {
    x: ((e.clientX - rect.left) * DRAW_W) / rect.width,
    y: ((e.clientY - rect.top) * DRAW_H) / rect.height,
  };
}

function drawPointerDown(e) {
  const p = canvasPos(e);
  const t = draw.tool;
  if (t === "pen" || t === "highlighter" || t === "eraser") {
    draw.active = { type: t, color: draw.color, width: draw.width, points: [p] };
  } else if (t === "line" || t === "arrow" || t === "rect" || t === "ellipse") {
    draw.active = { type: t, color: draw.color, width: draw.width, x0: p.x, y0: p.y, x1: p.x, y1: p.y };
  } else if (t === "text") {
    if (draw.text.trim()) {
      draw.actions.push({ type: "text", color: draw.color, size: 22, text: draw.text, x: p.x, y: p.y });
      draw.undone = [];
      drawRebuildStrokes();
      drawRender();
    }
    return;
  }
  try {
    draw.canvas.setPointerCapture(e.pointerId);
  } catch {
    /* no-op */
  }
  drawRender();
}

function drawPointerMove(e) {
  if (!draw.active) return;
  const p = canvasPos(e);
  const a = draw.active;
  if (a.type === "pen" || a.type === "highlighter" || a.type === "eraser") a.points.push(p);
  else if (a.type === "line" || a.type === "arrow" || a.type === "rect" || a.type === "ellipse") {
    a.x1 = p.x;
    a.y1 = p.y;
  } else return;
  drawRebuildStrokes();
  drawRender();
}

function drawPointerUp() {
  if (!draw.active) return;
  const a = draw.active;
  let valid = true;
  if (a.type === "pen" || a.type === "highlighter" || a.type === "eraser") {
    if (!a.points.length) valid = false;
  } else if (a.type === "line" || a.type === "arrow" || a.type === "rect" || a.type === "ellipse") {
    if (Math.abs(a.x1 - a.x0) < 1 && Math.abs(a.y1 - a.y0) < 1) valid = false;
  }
  draw.active = null;
  if (valid) {
    draw.actions.push(a);
    draw.undone = [];
  }
  drawRebuildStrokes();
  drawRender();
}

function drawUndo() {
  if (!draw.actions.length) return;
  draw.undone.push(draw.actions.pop());
  drawRebuildStrokes();
  drawRender();
}
function drawRedo() {
  if (!draw.undone.length) return;
  draw.actions.push(draw.undone.pop());
  drawRebuildStrokes();
  drawRender();
}
function drawClear() {
  draw.actions = [];
  draw.undone = [];
  drawRebuildStrokes();
  drawRender();
}

function drawLoadImageFile(file) {
  if (!file || !file.type.startsWith("image/")) {
    toast("Please choose an image", "error");
    return;
  }
  const r = new FileReader();
  r.onload = () => drawLoadImage(r.result);
  r.readAsDataURL(file);
}

function drawLoadImage(src) {
  const img = new Image();
  img.crossOrigin = "anonymous";
  img.onload = () => {
    draw.image = img;
    drawPaintBase();
    drawRender();
  };
  img.onerror = () => toast("Could not load image", "error");
  img.src = src;
}

function updateDrawColorActive() {
  $$(".draw-swatch", $("#modal-root")).forEach((b) => b.classList.toggle("active", b.dataset.color === draw.color));
  const picker = $("#draw-color-picker");
  if (picker) picker.value = draw.color;
}

function drawDownload() {
  const a = document.createElement("a");
  a.href = exportDrawCanvas();
  a.download = `sketch-${Date.now()}.png`;
  a.click();
}

async function drawAttach() {
  const bot = selectedBot();
  const pod = selectedPod();
  if (!bot || !pod) {
    toast("No bot selected", "error");
    return;
  }
  try {
    const dataURL = exportDrawCanvas();
    const res = await uploadMedia(pod, dataURL, `sketch-${Date.now()}.png`);
    getAttachments(bot.id).push(res);
    closeModal();
    updateComposerAttachments(bot);
    const ta = $("#composer-input");
    if (ta) ta.focus();
    toast("Sketch attached", "ok");
  } catch (e) {
    toast(e.message, "error");
  }
}

// ---------------------------------------------------------------------------
// 8. Interview interface
// ---------------------------------------------------------------------------

function parseInterviewPrompt(m) {
  try {
    const p = JSON.parse(m.content);
    if (p && p.id && Array.isArray(p.questions)) return p;
  } catch {
    /* not JSON */
  }
  return null;
}

function findPrompt(interviewId) {
  const bot = selectedBot();
  if (!bot) return null;
  const thread = getThread(bot.id);
  for (const m of thread.messages || []) {
    if (m.event_type === "interview_prompt") {
      const p = parseInterviewPrompt(m);
      if (p && p.id === interviewId) return p;
    }
  }
  return null;
}

function getInterviewDraft(p) {
  if (!state.interviewDrafts.has(p.id)) {
    const byQ = new Map();
    for (const q of p.questions) byQ.set(q.id, { selected: new Set(), useOther: false, other: "", skipped: false });
    state.interviewDrafts.set(p.id, { step: 0, viewAll: false, notesOpen: false, notes: "", submitting: false, byQ });
  }
  return state.interviewDrafts.get(p.id);
}

function questionAnswered(d, q) {
  const qd = d.byQ.get(q.id);
  return qd && (qd.selected.size > 0 || (qd.useOther && qd.other.trim() !== ""));
}

function questionSkipped(d, q) {
  const qd = d.byQ.get(q.id);
  return Boolean(qd && qd.skipped && !questionAnswered(d, q));
}

function questionResolved(d, q) {
  return Boolean(questionAnswered(d, q) || questionSkipped(d, q));
}

function allQuestionsResolved(p, d) {
  return p.questions.length > 0 && p.questions.every((q) => questionResolved(d, q));
}

function renderInterviewPrompt(m, pod, ctx) {
  const p = parseInterviewPrompt(m);
  if (!p) return renderEventMessage(m, pod);
  const active = ctx.activeInterviewIds && ctx.activeInterviewIds.has(p.id);
  if (!active) {
    return `<div class="msg interview-done" id="msg-${m.seq}"><div class="interview-completed"><span class="interview-check">✓</span><span>Interview completed · ${esc(p.title || "Clarifying Questions")}</span></div></div>`;
  }
  const d = getInterviewDraft(p);
  return `<div class="interview-host" id="interview-${escAttr(p.id)}" data-interview-host="${escAttr(p.id)}">${renderActiveInterview(p, d)}</div>`;
}

function renderInterviewResponse(m) {
  const body = renderMarkdown(unwrapEventContent(m.content));
  const when = fmtShortWhen(m.created_at);
  return `
    <div class="msg interview-response" id="msg-${m.seq}" data-created-at="${escAttr(m.created_at || "")}">
      <div class="turn-bar"><span class="event-badge interview">Interview Answers</span>${when ? `<span class="turn-time" title="${escAttr(fmtDate(m.created_at))}">${esc(when)}</span>` : ""}</div>
      <div class="msg-body">${body}</div>
    </div>`;
}

function renderActiveInterview(p, d) {
  const n = p.questions.length;
  if (!n) {
    return `<div class="interview-card"><div class="interview-body"><div class="muted small">No questions to show.</div></div></div>`;
  }
  const step = Math.min(d.step, Math.max(0, n - 1));
  const viewAll = n > 1 && d.viewAll;
  const answeredCount = p.questions.filter((q) => questionAnswered(d, q)).length;
  const questions = viewAll ? p.questions : [p.questions[step]];
  const qsHtml = questions.map((q) => renderInterviewQuestion(p, d, q)).join("");
  const header = `
    <div class="interview-head">
      <span class="interview-pill">Interview</span>
      <span class="interview-title">${esc(p.title || "Clarifying Questions")}</span>
      <span class="interview-step">
        ${n > 1 ? (viewAll ? `<span class="step-count">All questions</span>` : `<span class="step-count">Question ${step + 1} of ${n}</span>`) : ""}
        ${
          n > 1
            ? `<div class="view-toggle">
                <button type="button" class="view-btn ${viewAll ? "active" : ""}" data-action="interview-viewall" data-interview-id="${escAttr(p.id)}" data-all="1">All questions</button>
                <button type="button" class="view-btn ${!viewAll ? "active" : ""}" data-action="interview-viewall" data-interview-id="${escAttr(p.id)}" data-all="0">Step-by-step</button>
              </div>`
            : ""
        }
      </span>
    </div>`;
  const footer = renderInterviewFooter(p, d, step, n, viewAll, answeredCount);
  return `<div class="interview-card">${header}<div class="interview-body">${qsHtml}</div>${footer}</div>`;
}

function renderInterviewQuestion(p, d, q) {
  const qd = d.byQ.get(q.id) || { selected: new Set(), useOther: false, other: "" };
  const hint = q.multi_select ? "Select all that apply" : "Choose one";
  const options = (q.options || []).map((opt, i) => renderInterviewOption(p, q, qd, opt, i)).join("");
  const other = q.allow_other !== false ? renderInterviewOther(p, q, qd) : "";
  const viewAll = p.questions.length > 1 && d.viewAll;
  const qSkipped = questionSkipped(d, q);
  const skipBtn = viewAll
    ? `<button type="button" class="btn ghost small interview-q-skip ${qSkipped ? "active" : ""}" data-action="interview-skip-question" data-interview-id="${escAttr(p.id)}" data-qid="${escAttr(q.id)}">${qSkipped ? "✓ Skipped" : "Skip question"}</button>`
    : "";
  return `
    <div class="interview-q ${qSkipped ? "is-skipped" : ""}">
      <div class="interview-q-top">
        ${q.header ? `<span class="interview-q-header">${esc(q.header)}</span>` : ""}
        <span class="interview-q-hint">${esc(hint)}</span>
        ${skipBtn}
      </div>
      <div class="interview-q-text">${renderMarkdown(q.question)}</div>
      <div class="interview-options">${options}${other}</div>
    </div>`;
}

function renderInterviewOption(p, q, qd, opt, i) {
  const rec = /^\(recommended\)\s*/i.test(opt);
  const display = opt.replace(/^\(recommended\)\s*/i, "").trim();
  const selected = qd.selected.has(opt);
  const isCheck = q.multi_select;
  const glyph = selected ? (isCheck ? "☑" : "◉") : isCheck ? "☐" : "○";
  return `
    <div class="interview-option ${selected ? "selected" : ""}" data-action="interview-option" data-interview-id="${escAttr(p.id)}" data-qid="${escAttr(q.id)}" data-opt="${escAttr(opt)}" role="option" aria-selected="${selected}">
      <span class="opt-indicator ${isCheck ? "check" : "radio"}">${glyph}</span>
      <span class="opt-key">${i + 1}</span>
      <span class="opt-label">${esc(display)}</span>
      ${rec ? `<span class="opt-recommended">Recommended</span>` : ""}
    </div>`;
}

function renderInterviewOther(p, q, qd) {
  const isCheck = q.multi_select;
  const glyph = qd.useOther ? (isCheck ? "☑" : "◉") : isCheck ? "☐" : "○";
  const mic = sttEnabled()
    ? `<button type="button" class="icon-btn interview-other-mic" data-action="voice-interview-other" data-interview-id="${escAttr(p.id)}" data-qid="${escAttr(q.id)}" title="Dictate your answer">🎙</button>`
    : "";
  return `
    <div class="interview-option other ${qd.useOther ? "selected" : ""}" data-action="interview-other" data-interview-id="${escAttr(p.id)}" data-qid="${escAttr(q.id)}" role="option">
      <span class="opt-indicator ${isCheck ? "check" : "radio"}">${glyph}</span>
      <span class="opt-key">✎</span>
      <span class="opt-label">Other / Custom…</span>
      <input class="opt-other-input" type="text" data-other-input="${escAttr(q.id)}" placeholder="${escAttr(q.placeholder || "Type your own answer…")}" value="${escAttr(qd.other)}" />
      ${mic}
    </div>`;
}

function renderInterviewFooter(p, d, step, n, viewAll, answeredCount) {
  const notesToggle = `<button type="button" class="btn ghost small" data-action="interview-notes-toggle" data-interview-id="${escAttr(p.id)}">${d.notesOpen ? "– Notes" : "+ Add notes"}</button>`;
  const notesMic = sttEnabled()
    ? `<button type="button" class="icon-btn interview-mic" data-action="voice-interview-notes" data-interview-id="${escAttr(p.id)}" title="Dictate notes">🎙</button>`
    : "";
  const notes = d.notesOpen
    ? `<div class="interview-notes"><div class="interview-notes-row"><textarea data-notes-input rows="2" placeholder="Anything else the bot should know…">${esc(d.notes)}</textarea>${notesMic}</div></div>`
    : "";
  const resolvedCount = p.questions.filter((q) => questionResolved(d, q)).length;
  const allResolved = n > 1 && resolvedCount === n;
  const submitBtn = (label) =>
    `<button type="button" class="btn primary" data-action="interview-submit" data-interview-id="${escAttr(p.id)}" ${d.submitting ? "disabled" : ""}>${d.submitting ? `<span class="spinner"></span> Submitting…` : label}</button>`;

  let actions = "";
  if (n === 1) {
    const skip = `<button type="button" class="btn ghost small" data-action="interview-skip" data-interview-id="${escAttr(p.id)}">Skip</button>`;
    actions = `<div class="interview-foot-actions">${skip}${submitBtn("Submit Answer")}</div>`;
  } else if (viewAll) {
    actions = allResolved
      ? `<div class="interview-foot-actions">${submitBtn(answeredCount === 0 ? "Submit (All Skipped)" : `Submit Answers (${answeredCount}/${n})`)}</div>`
      : `<div class="interview-foot-actions"><span class="muted small">${resolvedCount} of ${n} answered or skipped</span></div>`;
  } else {
    const curQ = p.questions[step];
    const curSkipped = questionSkipped(d, curQ);
    const skipBtn = `<button type="button" class="btn ghost small ${curSkipped ? "active" : ""}" data-action="interview-skip-question" data-interview-id="${escAttr(p.id)}" data-qid="${escAttr(curQ.id)}">${curSkipped ? "✓ Question skipped" : "Skip question"}</button>`;
    const back = step > 0 ? `<button type="button" class="btn small" data-action="interview-back" data-interview-id="${escAttr(p.id)}">← Back</button>` : "";
    const next =
      step < n - 1
        ? `<button type="button" class="btn small ${questionResolved(d, curQ) ? "primary" : ""}" data-action="interview-next" data-interview-id="${escAttr(p.id)}">Next →</button>`
        : "";
    const nav = `<div class="interview-nav">${back}${next}</div>`;
    const review =
      step === n - 1 && !allResolved
        ? `<button type="button" class="btn small" data-action="interview-jump-unresolved" data-interview-id="${escAttr(p.id)}">Review unanswered (${n - resolvedCount}) →</button>`
        : "";
    const submit = allResolved ? submitBtn(answeredCount === 0 ? "Submit (All Skipped)" : `Submit Answers (${answeredCount}/${n})`) : "";
    actions = `<div class="interview-foot-actions">${skipBtn}${nav}${review}${submit}</div>`;
  }
  return `<div class="interview-foot">${notesToggle}${notes}${actions}</div>`;
}

function wireInterviewCard(host, p) {
  const d = getInterviewDraft(p);
  host.querySelectorAll("[data-other-input]").forEach((input) => {
    input.addEventListener("input", () => {
      const qid = input.dataset.otherInput;
      const qd = d.byQ.get(qid);
      if (!qd) return;
      const q = p.questions.find((x) => x.id === qid);
      if (!q) return;
      const wasResolved = questionResolved(d, q);
      qd.other = input.value;
      qd.useOther = true;
      if (qd.other.trim() !== "") qd.skipped = false;
      if (!q.multi_select) qd.selected.clear();
      const row = input.closest(".interview-option");
      if (row) {
        row.classList.add("selected");
        const ind = row.querySelector(".opt-indicator");
        if (ind) ind.textContent = q.multi_select ? "☑" : "◉";
      }
      if (questionResolved(d, q) !== wasResolved) {
        const foot = host.querySelector(".interview-foot");
        if (foot) {
          const n = p.questions.length;
          const step = Math.min(d.step, Math.max(0, n - 1));
          const viewAll = n > 1 && d.viewAll;
          const answeredCount = p.questions.filter((x) => questionAnswered(d, x)).length;
          foot.outerHTML = renderInterviewFooter(p, d, step, n, viewAll, answeredCount);
        }
      }
    });
  });
  host.querySelectorAll("[data-notes-input]").forEach((ta) => {
    ta.addEventListener("input", () => {
      d.notes = ta.value;
    });
  });
}

function wireInterviews(root) {
  root.querySelectorAll("[data-interview-host]").forEach((host) => {
    const p = findPrompt(host.dataset.interviewHost);
    if (p) wireInterviewCard(host, p);
  });
}

function updateInterviewCard(id) {
  const p = findPrompt(id);
  if (!p) return;
  const host = document.getElementById("interview-" + id);
  if (!host) return;
  const d = getInterviewDraft(p);
  host.innerHTML = renderActiveInterview(p, d);
  wireInterviewCard(host, p);
}

function handleInterviewOption(el) {
  const id = el.dataset.interviewId;
  const qid = el.dataset.qid;
  const opt = el.dataset.opt;
  const p = findPrompt(id);
  if (!p) return;
  const d = getInterviewDraft(p);
  const qd = d.byQ.get(qid);
  const q = p.questions.find((x) => x.id === qid);
  if (!qd || !q) return;
  if (q.multi_select) {
    if (qd.selected.has(opt)) qd.selected.delete(opt);
    else qd.selected.add(opt);
  } else {
    qd.selected = new Set([opt]);
    qd.useOther = false;
  }
  qd.skipped = false;
  updateInterviewCard(id);
}

function handleInterviewOther(el, rawTarget) {
  const id = el.dataset.interviewId;
  const qid = el.dataset.qid;
  const p = findPrompt(id);
  if (!p) return;
  const d = getInterviewDraft(p);
  const qd = d.byQ.get(qid);
  const q = p.questions.find((x) => x.id === qid);
  if (!qd || !q) return;
  if (rawTarget && rawTarget.tagName === "INPUT" && qd.useOther && (q.multi_select || qd.selected.size === 0)) {
    return;
  }
  qd.useOther = true;
  if (!q.multi_select) qd.selected.clear();
  updateInterviewCard(id);
  const input = document.querySelector(`[data-other-input="${qid}"]`);
  if (input) input.focus();
}

function handleInterviewNav(el, dir) {
  const id = el.dataset.interviewId;
  const p = findPrompt(id);
  if (!p) return;
  const d = getInterviewDraft(p);
  d.step = Math.min(Math.max(0, d.step + dir), p.questions.length - 1);
  updateInterviewCard(id);
}

function handleInterviewViewAll(el) {
  const id = el.dataset.interviewId;
  const p = findPrompt(id);
  if (!p) return;
  const d = getInterviewDraft(p);
  d.viewAll = el.dataset.all === "1";
  updateInterviewCard(id);
}

function handleInterviewNotesToggle(el) {
  const id = el.dataset.interviewId;
  const p = findPrompt(id);
  if (!p) return;
  const d = getInterviewDraft(p);
  d.notesOpen = !d.notesOpen;
  updateInterviewCard(id);
}

function handleInterviewSkipQuestion(el) {
  const id = el.dataset.interviewId;
  const qid = el.dataset.qid;
  const p = findPrompt(id);
  if (!p) return;
  const d = getInterviewDraft(p);
  const qd = d.byQ.get(qid);
  const q = p.questions.find((x) => x.id === qid);
  if (!qd || !q) return;
  const n = p.questions.length;
  const viewAll = n > 1 && d.viewAll;
  const wasAnswered = questionAnswered(d, q);

  if (viewAll && !wasAnswered) {
    qd.skipped = !qd.skipped;
  } else {
    qd.selected.clear();
    qd.useOther = false;
    qd.skipped = true;
  }

  if (n > 1 && !viewAll) {
    const nextIdx = (from) => {
      for (let i = from; i < n; i++) {
        if (!questionResolved(d, p.questions[i])) return i;
      }
      return -1;
    };
    let target = nextIdx(d.step + 1);
    if (target === -1) target = nextIdx(0);
    if (target === -1) {
      // All questions are now resolved: land on the last step where Submit is visible.
      d.step = n - 1;
    } else {
      d.step = target;
    }
  }
  updateInterviewCard(id);
}

function handleInterviewJumpUnresolved(el) {
  const id = el.dataset.interviewId;
  const p = findPrompt(id);
  if (!p) return;
  const d = getInterviewDraft(p);
  const idx = p.questions.findIndex((q) => !questionResolved(d, q));
  if (idx >= 0) d.step = idx;
  updateInterviewCard(id);
}

async function submitInterview(id, opts = {}) {
  const bot = selectedBot();
  const pod = selectedPod();
  if (!bot) return;
  if (pod && isPodLocked(pod)) {
    openUnlockPodModal(pod.id, () => submitInterview(id, opts));
    return;
  }
  const p = findPrompt(id);
  if (!p) return;
  const d = getInterviewDraft(p);
  if (d.submitting) return;
  const answers = [];
  for (const q of p.questions) {
    const qd = d.byQ.get(q.id);
    if (!qd) continue;
    const selected = [...qd.selected];
    const other = qd.useOther ? qd.other.trim() : "";
    if (selected.length || other) {
      answers.push({ question_id: q.id, header: q.header || "", question: q.question, selected, other });
    } else if (qd.skipped) {
      answers.push({ question_id: q.id, header: q.header || "", question: q.question, selected: [], other: "", skipped: true });
    }
  }
  const allSkippedNoNotes = !opts.skipped && p.questions.length > 0 && answers.every((a) => a.skipped) && !d.notes.trim();
  d.submitting = true;
  updateInterviewCard(id);
  try {
    await api(`/api/bots/${bot.id}/interview-reply`, {
      method: "POST",
      body: {
        interview_id: id,
        title: p.title || "",
        answers,
        notes: d.notes.trim(),
        skipped: Boolean(opts.skipped || allSkippedNoNotes),
      },
    });
    toast(opts.skipped ? "Interview skipped" : "Answer submitted", "ok");
  } catch (e) {
    d.submitting = false;
    updateInterviewCard(id);
    toast(e.message, "error");
  }
}

// ---------------------------------------------------------------------------
// 8b. Zero-exposure secret input & explicit-dismissal chat alerts
// ---------------------------------------------------------------------------

function alertCategoryLabel(cat) {
  if (cat === "secret_exposure") return "Secret Exposure";
  if (cat === "security") return "Security Alert";
  if (cat === "action_required") return "Action Required";
  return "Alert";
}

function alertSeverityIcon(sev) {
  if (sev === "critical") return "🚨";
  if (sev === "warning") return "⚠️";
  return "ℹ️";
}

function parseSecretPrompt(m) {
  try {
    const obj = JSON.parse(m.content);
    if (!obj || typeof obj.id !== "string" || typeof obj.path !== "string") return null;
    const kind = obj.kind === "env" ? "env" : "file";
    return {
      id: obj.id,
      kind,
      name: typeof obj.name === "string" ? obj.name : "",
      description: typeof obj.description === "string" ? obj.description : "",
      path: obj.path,
      var_name: typeof obj.var_name === "string" ? obj.var_name : "",
      overwrite: Boolean(obj.overwrite),
      trailing_newline: Boolean(obj.trailing_newline),
      file_exists: Boolean(obj.file_exists),
      var_exists: Boolean(obj.var_exists),
    };
  } catch {
    return null;
  }
}

function parseUserAlert(m) {
  try {
    const obj = JSON.parse(m.content);
    if (!obj || typeof obj.id !== "string" || typeof obj.title !== "string") return null;
    const severity = obj.severity === "warning" || obj.severity === "info" ? obj.severity : "critical";
    const category = ["secret_exposure", "security", "action_required", "notice"].includes(obj.category) ? obj.category : "secret_exposure";
    return {
      id: obj.id,
      severity,
      category,
      title: obj.title,
      message: typeof obj.message === "string" ? obj.message : "",
      created_at: typeof obj.created_at === "string" ? obj.created_at : "",
    };
  } catch {
    return null;
  }
}

function findSecretPrompt(secretId) {
  const bot = selectedBot();
  if (!bot) return null;
  const thread = getThread(bot.id);
  for (const m of thread.messages || []) {
    if (m.event_type === "secret_prompt") {
      const p = parseSecretPrompt(m);
      if (p && p.id === secretId) return p;
    }
  }
  return null;
}

function getSecretDraft(p) {
  if (!state.secretDrafts.has(p.id)) {
    state.secretDrafts.set(p.id, { value: "", reveal: false, multiline: false, submitting: false });
  }
  return state.secretDrafts.get(p.id);
}

function findMessageBySeq(seq) {
  const bot = selectedBot();
  if (!bot) return null;
  const thread = getThread(bot.id);
  const n = Number(seq);
  return (thread.messages || []).find((m) => Number(m.seq) === n) || null;
}

function renderSecretPrompt(m, pod, ctx) {
  const p = parseSecretPrompt(m);
  if (!p) return renderEventMessage(m, pod);
  const active = ctx.activeSecretIds && ctx.activeSecretIds.has(p.id);
  if (!active) {
    return `<div class="msg secret-completed" id="msg-${m.seq}">🔐 Secret prompt: <strong>${esc(p.name)}</strong> → <code>${esc(p.path)}</code>${p.kind === "env" && p.var_name ? ` (<code>${esc(p.var_name)}</code>)` : ""}</div>`;
  }
  return renderActiveSecretCard(m.seq, p);
}

function renderActiveSecretCard(seq, p) {
  const d = getSecretDraft(p);
  const msg = findMessageBySeq(seq);
  const when = fmtShortWhen(msg && msg.created_at);
  const kindTag = p.kind === "env" ? ".env Variable · 0600" : "Secret File · 0600";
  const varChip = p.kind === "env" && p.var_name && p.var_name !== p.name ? `<code class="secret-var-chip">${esc(p.var_name)}</code>` : "";

  let actionRow = "";
  if (p.kind === "file") {
    actionRow = p.file_exists ? "Overwrites existing file (chmod 0600)" : "Creates new file (chmod 0600)";
    if (p.trailing_newline) actionRow += " · trailing newline";
  } else {
    actionRow = !p.file_exists
      ? "Creates new .env file (chmod 0600)"
      : p.var_exists
        ? "Updates existing variable in .env (chmod 0600)"
        : "Appends variable to existing .env (chmod 0600)";
  }

  const placeholder = p.kind === "env" ? `Enter value for ${p.var_name}…` : `Enter ${p.name}…`;
  let inputHtml = "";
  if (d.multiline) {
    inputHtml = `<textarea rows="4" class="secret-value-input secret-textarea ${d.reveal ? "" : "is-obscured"}" data-secret-input="${escAttr(p.id)}" spellcheck="false" autocapitalize="off" autocorrect="off" placeholder="${escAttr(`Enter multiline secret for ${p.name}…`)}" ${d.submitting ? "disabled" : ""}></textarea>`;
  } else {
    inputHtml = `<input type="${d.reveal ? "text" : "password"}" class="secret-value-input" data-secret-input="${escAttr(p.id)}" autocomplete="new-password" spellcheck="false" autocapitalize="off" autocorrect="off" data-lpignore="true" data-1p-ignore="true" placeholder="${escAttr(placeholder)}" ${d.submitting ? "disabled" : ""} />`;
  }

  return `
    <div class="msg secret-card" id="msg-${seq}" data-secret-card="${escAttr(p.id)}">
      <div class="secret-head">
        <span class="secret-pill">🔐 Secure Secret Input</span>
        <span class="secret-kind-tag">${esc(kindTag)}</span>
        ${when ? `<span class="secret-when" title="${escAttr(fmtDate(msg.created_at))}">${esc(when)}</span>` : ""}
      </div>
      <div class="secret-title">${esc(p.name)}${varChip}</div>
      ${p.description ? `<div class="secret-desc">${esc(p.description)}</div>` : ""}
      <div class="secret-target-box">
        <div class="secret-target-row"><span class="secret-target-label">Target</span><code>${esc(p.path)}</code></div>
        ${p.kind === "env" ? `<div class="secret-target-row"><span class="secret-target-label">Variable</span><code>${esc(p.var_name)}</code></div>` : ""}
        <div class="secret-target-row"><span class="secret-target-label">Action</span><span class="secret-target-action">${esc(actionRow)}</span></div>
      </div>
      <div class="secret-input-wrap">
        <div class="secret-input-row">
          ${inputHtml}
          <button type="button" class="btn ghost small" data-action="secret-toggle-reveal" data-secret-id="${escAttr(p.id)}" ${d.submitting ? "disabled" : ""}>${d.reveal ? "🙈 Hide" : "👁 Show"}</button>
          <button type="button" class="btn ghost small" data-action="secret-toggle-multiline" data-secret-id="${escAttr(p.id)}" ${d.submitting ? "disabled" : ""}>${d.multiline ? "Single-line" : "Multiline"}</button>
        </div>
      </div>
      <div class="secret-assurance">Zero-exposure write: Ratchet writes this secret directly into /workspace (mode 0600) without sending its value to the agent, chat transcript, or logs.</div>
      <div class="secret-foot">
        <button type="button" class="btn ghost small" data-action="secret-cancel" data-secret-id="${escAttr(p.id)}" ${d.submitting ? "disabled" : ""}>Decline</button>
        <button type="button" class="btn primary" data-action="secret-submit" data-secret-id="${escAttr(p.id)}" ${!d.value || d.submitting ? "disabled" : ""}>${d.submitting ? "Saving…" : "🔒 Save Secret"}</button>
      </div>
    </div>`;
}

function renderPinnedAlertBanner(bot, { alert, seq }) {
  const dismissing = state.dismissingAlerts.has(alert.id);
  return `
    <div class="alert-banner ${escAttr(alert.severity)}" data-alert-banner="${escAttr(alert.id)}" role="alert">
      <span class="alert-severity-icon">${alertSeverityIcon(alert.severity)}</span>
      <span class="alert-cat-pill ${escAttr(alert.severity)}">${esc(alertCategoryLabel(alert.category))}</span>
      <div class="alert-banner-main">
        <div class="alert-banner-head"><strong class="alert-banner-title">${esc(alert.title)}</strong></div>
        <div class="alert-banner-msg">${renderMarkdown(alert.message || "")}</div>
      </div>
      <div class="alert-banner-actions">
        <button type="button" class="btn ghost small" data-action="jump-alert-msg" data-seq="${escAttr(seq)}">View in chat</button>
        <button type="button" class="btn small alert-dismiss-btn" data-action="dismiss-bot-alert" data-bot-id="${escAttr(bot.id)}" data-alert-id="${escAttr(alert.id)}" ${dismissing ? "disabled" : ""}>${dismissing ? "Dismissing…" : "Dismiss Alert"}</button>
      </div>
    </div>`;
}

function renderUserAlert(m, pod, ctx) {
  const alert = parseUserAlert(m);
  if (!alert) return renderEventMessage(m, pod);
  const active = ctx.activeAlertIds && ctx.activeAlertIds.has(alert.id);
  const dismissing = state.dismissingAlerts.has(alert.id);
  if (!active) {
    return `<div class="msg alert-dismissed-pill" id="msg-${m.seq}"><span>${alertSeverityIcon(alert.severity)}</span> <span class="alert-dismissed-title">${esc(alert.title)}</span> <span class="muted">· Dismissed</span></div>`;
  }
  const when = fmtShortWhen(m.created_at || alert.created_at);
  const botId = m.bot_id || (selectedBot() && selectedBot().id) || "";
  return `
    <div class="msg alert-card ${escAttr(alert.severity)}" id="msg-${m.seq}" data-alert-card="${escAttr(alert.id)}" role="alert">
      <div class="alert-card-head">
        <span class="alert-severity-icon">${alertSeverityIcon(alert.severity)}</span>
        <span class="alert-cat-pill ${escAttr(alert.severity)}">${esc(alertCategoryLabel(alert.category))}</span>
        ${when ? `<span class="alert-card-when" title="${escAttr(fmtDate(m.created_at || alert.created_at))}">${esc(when)}</span>` : ""}
      </div>
      <div class="alert-card-title">${esc(alert.title)}</div>
      <div class="alert-card-body">${renderMarkdown(alert.message || "")}</div>
      <div class="alert-card-foot">
        <button type="button" class="btn small alert-dismiss-btn" data-action="dismiss-bot-alert" data-bot-id="${escAttr(botId)}" data-alert-id="${escAttr(alert.id)}" ${dismissing ? "disabled" : ""}>${dismissing ? "Dismissing…" : "✓ Dismiss Alert"}</button>
      </div>
    </div>`;
}

function wireSecretCard(card) {
  const secretId = card.dataset.secretCard;
  const p = findSecretPrompt(secretId);
  if (!p) return;
  const d = getSecretDraft(p);
  const inputEl = card.querySelector("[data-secret-input]");
  if (inputEl) inputEl.value = d.value;
  const submitBtn = card.querySelector('[data-action="secret-submit"]');
  if (submitBtn) submitBtn.disabled = !d.value || d.submitting;
  if (!inputEl) return;
  inputEl.addEventListener("input", () => {
    d.value = inputEl.value;
    if (submitBtn) submitBtn.disabled = !d.value || d.submitting;
  });
  if (inputEl.tagName === "INPUT") {
    inputEl.addEventListener("keydown", (e) => {
      if (e.key === "Enter" && !e.shiftKey) {
        e.preventDefault();
        if (d.value && !d.submitting) void submitSecretPrompt(secretId);
      }
    });
  }
}

function wireSecrets(root) {
  if (!root) return;
  if (root.matches && root.matches("[data-secret-card]")) wireSecretCard(root);
  root.querySelectorAll("[data-secret-card]").forEach(wireSecretCard);
}

function updateSecretCard(secretId) {
  const p = findSecretPrompt(secretId);
  if (!p) return;
  const card = document.querySelector(`[data-secret-card="${CSS.escape(secretId)}"]`);
  if (!card) return;
  const seq = Number(card.id.replace(/^msg-/, "")) || 0;
  const tmp = document.createElement("div");
  tmp.innerHTML = renderActiveSecretCard(seq, p).trim();
  const newCard = tmp.firstElementChild;
  if (newCard) {
    card.replaceWith(newCard);
    wireSecrets(newCard);
  }
}

async function submitSecretPrompt(secretId, opts = {}) {
  const bot = selectedBot();
  const pod = selectedPod();
  if (!bot) return;
  if (pod && isPodLocked(pod)) {
    openUnlockPodModal(pod.id, () => submitSecretPrompt(secretId, opts));
    return;
  }
  const cancelled = Boolean(opts.cancelled);
  const p = findSecretPrompt(secretId);
  if (!p) return;
  const d = getSecretDraft(p);
  if (d.submitting) return;
  if (!cancelled && !d.value) return;
  d.submitting = true;
  updateSecretCard(secretId);
  try {
    const saved = await api(`/api/bots/${bot.id}/secret`, {
      method: "POST",
      body: { secret_id: secretId, value: cancelled ? "" : d.value, cancelled },
    });
    d.value = "";
    state.secretDrafts.delete(secretId);
    const thread = getThread(bot.id);
    if (saved && saved.seq != null && !thread.messages.some((x) => x.seq === saved.seq)) {
      thread.messages.push(saved);
      thread.messages.sort((a, b) => a.seq - b.seq);
    }
    updateThreadHead(bot);
    updateThreadBanner(bot, pod);
    updateThreadTimeline(bot, pod, { scroll: "bottom" });
    toast(cancelled ? "Secret declined" : "Secret saved", "ok");
  } catch (err) {
    if (err.status === 423) {
      d.submitting = false;
      updateSecretCard(secretId);
      openUnlockPodModal(pod.id, () => submitSecretPrompt(secretId, opts));
      return;
    }
    d.submitting = false;
    updateSecretCard(secretId);
    toast(err.message, "error");
  }
}

async function dismissBotAlert(botId, alertId) {
  if (!botId || !alertId || state.dismissingAlerts.has(alertId)) return;
  state.dismissingAlerts.add(alertId);
  updateThreadBanner(selectedBot(), selectedPod());
  updateThreadTimeline(selectedBot(), selectedPod(), { scroll: "keep" });
  try {
    const saved = await api(`/api/bots/${encodeURIComponent(botId)}/alerts/${encodeURIComponent(alertId)}/dismiss`, { method: "POST", body: {} });
    const thread = getThread(botId);
    if (saved && saved.seq != null && !thread.messages.some((x) => x.seq === saved.seq)) {
      thread.messages.push(saved);
      thread.messages.sort((a, b) => a.seq - b.seq);
    }
  } catch (err) {
    toast(err.message, "error");
  } finally {
    state.dismissingAlerts.delete(alertId);
    updateThreadBanner(selectedBot(), selectedPod());
    updateThreadTimeline(selectedBot(), selectedPod(), { scroll: "keep" });
    renderSidebar();
  }
}

function jumpToAlertMsg(seq) {
  const scrollEl = $("#thread-scroll");
  if (!scrollEl) return;
  const el = scrollEl.querySelector(`#msg-${seq}`);
  if (el) el.scrollIntoView({ behavior: "smooth", block: "center" });
}

// ---------------------------------------------------------------------------
// 9. Modals (pods, bots, skills, schedules, logs)
// ---------------------------------------------------------------------------

function isModalOpen() {
  const root = $("#modal-root");
  return Boolean(root && root.childElementCount > 0);
}

function isFormOrInteractiveElement(el) {
  if (!el || el === document.body || el === document.documentElement) return false;
  if (el.isContentEditable) return true;
  const tag = (el.tagName || "").toUpperCase();
  if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT" || tag === "BUTTON" || tag === "OPTION" || tag === "SUMMARY") {
    return true;
  }
  if (typeof el.closest === "function") {
    if (
      el.closest(
        'input, textarea, select, button, summary, a[href], [contenteditable="true"], [role="button"], [role="switch"], [role="checkbox"], [role="menuitem"], [role="tab"], [role="textbox"], #ws-terminal-host, .xterm'
      )
    ) {
      return true;
    }
  }
  return false;
}

function openModal(title, bodyHTML, opts = {}) {
  flushBotAutosaveOnTeardown();
  stopPodTopPolling();
  state.speechHistoryModalBotId = "";
  if (isNarrowWorkspace()) pushMobileBackLayer("modal");
  const root = $("#modal-root");
  root.innerHTML = `
    <div class="modal-backdrop">
      <div class="modal ${opts.wide ? "wide" : ""} ${opts.className || ""}" role="dialog" aria-modal="true">
        <div class="modal-head"><h2>${esc(title)}</h2><button class="icon-btn" data-action="close-modal" aria-label="Close">×</button></div>
        <div class="modal-body">${bodyHTML}</div>
      </div>
    </div>`;
  const backdrop = root.querySelector(".modal-backdrop");
  backdrop.addEventListener("click", (e) => {
    if (e.target === backdrop) closeModal();
  });
  if (opts.onMount) opts.onMount(root, root.querySelector(".modal"));
}

function closeModal(opts = {}) {
  flushBotAutosaveOnTeardown();
  stopPodTopPolling();
  state.speechHistoryModalBotId = "";
  if (state.previewAvatarHead || state.previewAvatarConfig) {
    state.previewAvatarHead = "";
    state.previewAvatarConfig = "";
    syncAvatarTVMeta();
  }
  const root = $("#modal-root");
  const hadModal = Boolean(root && root.childElementCount > 0);
  if (root) root.innerHTML = "";
  if (hadModal) popMobileBackLayer("modal", Boolean(opts.fromPopstate));
}

function openImageLightbox(src) {
  stopPodTopPolling();
  if (isNarrowWorkspace()) pushMobileBackLayer("modal");
  const root = $("#modal-root");
  root.innerHTML = `
    <div class="lightbox-backdrop">
      <div class="lightbox-stage"><img src="${escAttr(src)}" alt=""></div>
      <button class="lightbox-close" data-action="close-modal">×</button>
    </div>`;
  const bd = root.querySelector(".lightbox-backdrop");
  bd.addEventListener("click", (e) => {
    if (e.target === bd) closeModal();
  });
}

function openSVGLightbox(svg) {
  stopPodTopPolling();
  if (isNarrowWorkspace()) pushMobileBackLayer("modal");
  const root = $("#modal-root");
  root.innerHTML = `
    <div class="lightbox-backdrop">
      <div class="lightbox-stage svg">${svg}</div>
      <button class="lightbox-close" data-action="close-modal">×</button>
    </div>`;
  const bd = root.querySelector(".lightbox-backdrop");
  bd.addEventListener("click", (e) => {
    if (e.target === bd) closeModal();
  });
}

function field(label, inputHTML, hint) {
  return `<div class="field"><label>${esc(label)}</label>${inputHTML}${hint ? `<div class="hint">${hint}</div>` : ""}</div>`;
}

function tabBar(name, tabs, active) {
  return `<div class="tabs">${tabs
    .map(([id, label]) => `<button type="button" class="tab ${id === active ? "active" : ""}" data-action="${name}" data-tab="${id}">${esc(label)}</button>`)
    .join("")}</div>`;
}

function switchTab(el) {
  const tab = el.dataset.tab;
  const modal = el.closest(".modal");
  $$(".tab", modal).forEach((t) => t.classList.toggle("active", t.dataset.tab === tab));
  $$("[data-pane]", modal).forEach((p) => (p.hidden = p.dataset.pane !== tab));
  const podFooter = modal.querySelector("[data-pod-form-footer]");
  if (podFooter) podFooter.hidden = !["general", "runtime", "access"].includes(tab);
  if (tab === "bots") refreshOpenPodBotsPane();
}

// --- Pod modal -------------------------------------------------------------

function slugifyPodInput(s) {
  return String(s || "")
    .toLowerCase()
    .trim()
    .replace(/[^a-z0-9]+/g, "-")
    .slice(0, 48)
    .replace(/^-+|-+$/g, "");
}

function previewNewPodDefaults(displayName) {
  const taken = new Set((state.pods || []).map((x) => x.slug));
  let nextN = 1;
  while (taken.has(`pod-${nextN}`)) nextN++;
  const defaultDisplay = `Pod ${nextN}`;
  const trimmed = String(displayName || "").trim();
  if (!trimmed) {
    return { displayPlaceholder: defaultDisplay, slugPlaceholder: `pod-${nextN}` };
  }
  const base = slugifyPodInput(trimmed);
  if (!base) {
    return { displayPlaceholder: defaultDisplay, slugPlaceholder: `pod-${nextN}` };
  }
  if (!taken.has(base)) {
    return { displayPlaceholder: defaultDisplay, slugPlaceholder: base };
  }
  let k = 2;
  while (taken.has(`${base}-${k}`)) k++;
  return { displayPlaceholder: defaultDisplay, slugPlaceholder: `${base}-${k}` };
}

// Compact hint for the Pod Settings SSH toggle: shows the SSH host and the
// canonical Zed / Emacs TRAMP / OpenSSH connection strings for this Pod.
function renderSSHHostHint(slug, encrypted) {
  const host = `${slug || "pod"}.ratchet`;
  return `
    <div class="ssh-host-hint">
      <div class="small muted" style="margin:8px 0 6px 2px">SSH host: <code class="mono">${esc(host)}</code></div>
      <div class="code-block" style="margin:0">
        <pre><code>ssh ${esc(host)}
zed ssh://${esc(host)}/workspace
/ssh:${esc(host)}:/workspace/</code></pre>
      </div>
      ${encrypted ? `<div class="small muted" style="margin:6px 0 0 2px">Encrypted Pods still require a FIDO2 hardware-key unlock before SSH connects.</div>` : ""}
    </div>`;
}

// Active "restore workspace from backup" selection on the New Pod modal. Reset
// cleanly every time `openPodModal` runs.
let newPodRestore = {
  file: null,
  kind: "", // "" | "7z" | "fido"
  parsedFido: null, // { header, headerLen, prefixAndHeader } when kind === "fido"
  keyring: null, // pre-fetched /api/security/archive-keyring
  useRecovery: false,
  submitting: false,
};

// Update the New Pod modal submit button label to reflect the restore mode.
function updateRestoreSubmitLabel() {
  const submitBtn = document.querySelector('#modal-root form[data-form="pod"] button[type="submit"]');
  if (!submitBtn) return;
  const r = newPodRestore;
  if (!r.file) {
    submitBtn.textContent = "Create Pod";
  } else if (r.kind === "7z" || (r.kind === "fido" && r.useRecovery)) {
    submitBtn.textContent = "Create & Restore Pod";
  } else {
    submitBtn.textContent = "🔑 Touch Key, Create & Restore";
  }
}

function openPodModal(existing, opts = {}) {
  const p = existing || {};
  const isNew = !existing;
  const activeTab = opts.initialTab || "general";
  newPodRestore = {
    file: null,
    kind: "",
    parsedFido: null,
    keyring: null,
    useRecovery: false,
    submitting: false,
  };
  const configTabs = [["general", "General"], ["runtime", "Runtime"], ["access", "Access"]];
  const tabs = isNew
    ? tabBar("pod-tab", configTabs, "general")
    : tabBar(
        "pod-tab",
        p.encrypted
          ? [["general", "General"], ["bots", "Bots"], ["runtime", "Runtime"], ["access", "Access"], ["vm", "Container"], ["binaries", "Binaries"], ["skills", "Skills"], ["danger", "Danger Zone"]]
          : [["general", "General"], ["bots", "Bots"], ["runtime", "Runtime"], ["access", "Access"], ["vm", "Container"], ["binaries", "Binaries"], ["webhooks", "Webhooks"], ["skills", "Skills"], ["danger", "Danger Zone"]],
        activeTab
      );

  const me = state.me || {};
  const initCPU = isNew ? (me.default_pod_cpus > 0 ? String(me.default_pod_cpus) : "") : p.cpu_limit > 0 ? String(p.cpu_limit) : "";
  const initMem = isNew ? (me.default_pod_memory_mb > 0 ? String(me.default_pod_memory_mb) : "") : p.memory_limit_mb > 0 ? String(p.memory_limit_mb) : "";
  const cpuMaxAttr = me.max_pod_cpus > 0 ? `max="${me.max_pod_cpus}"` : "";
  const memMaxAttr = me.max_pod_memory_mb > 0 ? `max="${me.max_pod_memory_mb}"` : "";
  const cpuHint = me.max_pod_cpus > 0 ? `0 or blank = max ${me.max_pod_cpus} cores (e.g. 0.5, 2)` : "0 or blank = unlimited (e.g. 0.5, 2, 4)";
  const memHint = me.max_pod_memory_mb > 0 ? `0 or blank = max ${me.max_pod_memory_mb} MB (e.g. 2048 = 2 GiB)` : "0 or blank = unlimited (e.g. 2048 = 2 GiB, 4096 = 4 GiB)";
  const defaultAutoLockHours = ((Number(me.default_auto_lock_seconds) || 43200) / 3600);
  const autoLockHoursVal = p.auto_lock_seconds > 0 ? Number((p.auto_lock_seconds / 3600).toFixed(2)) : defaultAutoLockHours;
  const lockedNow = isPodLocked(p);
  const vaultReady = Boolean(me.has_unlock_factors);

  const encryptionSection = isNew
    ? `
      <div class="vault-pod-box">
        <label class="toggle">
          <input type="checkbox" name="encrypted" id="pod-encrypted-cb">
          <span class="track"></span>
          <span class="label">${POD_LOCKED_EMOJI} Encrypt workspace volume (zero-knowledge gocryptfs)</span>
        </label>
        <div class="small muted" style="margin:4px 0 0 2px">
          Opt-in AES-256-GCM encryption at rest wrapped by your WebAuthn PRF hardware key and offline recovery key. Auto-locks when the FIDO auth timeout expires (12h default) and on every Ratchet restart. Incoming webhooks are disabled on encrypted Pods.
        </div>
        <div id="pod-encrypt-options" hidden style="margin-top:10px">
          ${
            !vaultReady
              ? `<div class="vault-warn-inline">
                   <span>⚠ Initialize Vault Security (register a WebAuthn PRF hardware key) before creating an encrypted Pod.</span>
                   <button type="button" class="btn small primary" data-action="open-security">🔑 Open Security Settings</button>
                 </div>`
              : ""
          }
          ${field(
            "FIDO auth auto-lockout (hours)",
            `<input type="number" name="auto_lock_hours" min="0.05" step="any" value="${escAttr(String(defaultAutoLockHours))}">`,
            "Default 12 hours after FIDO authentication — wipes the Pod's volume key from RAM and tears down the container when the auth window expires"
          )}
        </div>
      </div>`
    : p.encrypted
      ? `
      <div class="vault-pod-box">
        <div class="vault-pod-status-row">
          <div>
            <div style="font-weight:600">${lockedNow ? `${POD_LOCKED_EMOJI} Encrypted workspace · Locked` : `${POD_UNLOCKED_EMOJI} Encrypted workspace · Unlocked in RAM`}</div>
            <div class="small muted" id="pod-modal-autolock-status">${
              lockedNow
                ? "Volume key is not in memory; unlock with your hardware key or offline recovery key."
                : `Auto-locks ${fmtRelativeUntil(p.vm_status && p.vm_status.unlocked_until)} or on Ratchet restart.`
            }</div>
          </div>
          <div style="display:flex; gap:8px; flex-wrap:wrap; align-items:center">
          ${
            lockedNow
              ? `<button type="button" class="btn small primary" data-action="open-unlock-pod" data-pod-id="${escAttr(p.id)}">${POD_UNLOCKED_EMOJI} Unlock Pod</button>`
              : `<button type="button" class="btn small primary" data-action="pod-extend-unlock" data-pod-id="${escAttr(p.id)}" data-extend-pod-btn="${escAttr(p.id)}" title="Touch the FIDO2 security key that unlocked this Pod to extend its FIDO auth timeout (Shift+click for +24h)">🔑 Extend Timeout</button>
                 <button type="button" class="btn small danger" data-action="lock-pod" data-pod-id="${escAttr(p.id)}">${POD_LOCKED_EMOJI} Lock Pod</button>`
          }
          ${!lockedNow ? `<button type="button" class="btn small ghost" data-action="pod-export-workspace" data-pod-id="${escAttr(p.id)}">🔒 Export Pod (.7z.fido)</button>` : ""}
          <button type="button" class="btn small ghost" data-action="open-decrypt-archive">🔓 Decrypt .7z.fido…</button>
          </div>
        </div>
        <div class="small muted" style="margin:8px 0 0 0">Incoming webhooks are disabled on encrypted Pods.</div>
        <div style="margin-top:10px">
          ${field(
            "FIDO auth auto-lockout (hours)",
            `<input type="number" name="auto_lock_hours" min="0.05" step="any" value="${escAttr(String(autoLockHoursVal))}">`,
            "Duration after FIDO authentication before the Pod's volume key is wiped from RAM (extend anytime with your security key)"
          )}
        </div>
      </div>`
      : `<div class="small muted" style="margin-top:4px">Workspace volume is unencrypted (volume encryption can only be enabled when creating a new Pod).</div>`;

  const restoreSection = `
    <div class="vault-pod-box" style="margin-top:14px">
      <div style="font-weight:600; margin-bottom:8px">Restore Pod from backup (optional)</div>
      <div id="pod-restore-dropzone" class="fido-dropzone pod-restore-dropzone" tabindex="0" role="button" aria-label="Choose a .7z or .7z.fido Pod backup archive">
        <input type="file" id="pod-restore-file" accept=".7z,.fido,.7z.fido,application/x-7z-compressed,application/octet-stream" hidden>
        <div class="fido-dropzone-icon">📦</div>
        <div class="fido-dropzone-title">Restore a Pod from a <b>.7z</b> or <b>.7z.fido</b> backup <span class="muted">(optional)</span></div>
        <div class="small muted">Pod backups contain <code>/workspace</code> files, every active &amp; archived bot, their configuration, and their chat histories.</div>
        <div class="small muted">Drop archive here or click to browse</div>
      </div>
      <div id="pod-restore-card" hidden></div>
      <div id="pod-restore-error" class="fido-meta-error" hidden></div>
      <div id="pod-restore-progress-wrap" hidden>
        <div class="fido-progress"><div class="fido-progress-bar" id="pod-restore-progress-bar"></div></div>
        <div id="pod-restore-status" class="small muted" style="margin-top:8px"></div>
      </div>
    </div>`;

  const initDefaults = previewNewPodDefaults("");

  const body = `
    ${tabs}
    <form data-form="pod" data-pod-id="${escAttr(p.id || "")}">
      <div data-pane="general" ${activeTab === "general" ? "" : "hidden"}>
        <div class="field-row">
          ${field("Display name", `<input type="text" name="display_name" id="pod-display-name-input" value="${escAttr(p.display_name || "")}" placeholder="${escAttr(isNew ? initDefaults.displayPlaceholder : "My Pod")}">`)}
          ${field(
            isNew ? "Slug (optional)" : "Slug",
            `<input type="text" name="slug" id="pod-slug-input" value="${escAttr(p.slug || "")}" ${isNew ? "" : "disabled"} placeholder="${escAttr(isNew ? initDefaults.slugPlaceholder : "infra")}">`,
            isNew ? esc("Auto-generated if blank (used for Docker volume & cross-pod <slug>/<bot>)") : ""
          )}
        </div>
        ${encryptionSection}
        ${isNew ? restoreSection : ""}
      </div>
      <div data-pane="runtime" ${activeTab === "runtime" ? "" : "hidden"}>
        <div class="field-row">
          ${field("Sandbox image", `<input type="text" name="sandbox_image" value="${escAttr(p.sandbox_image || "")}" placeholder="ratchet-sandbox:latest">`)}
          ${field("Idle reap (seconds)", `<input type="number" name="idle_reap_seconds" min="10" value="${num(p.idle_reap_seconds, 120)}">`)}
        </div>
        <div class="field-row">
          ${field("Max CPU (cores)", `<input type="number" name="cpu_limit" min="0" step="0.05" ${cpuMaxAttr} value="${escAttr(initCPU)}" placeholder="Unlimited">`, cpuHint)}
          ${field("Max Memory (MB)", `<input type="number" name="memory_limit_mb" min="0" step="64" ${memMaxAttr} value="${escAttr(initMem)}" placeholder="Unlimited">`, memHint)}
        </div>
        ${
          !isNew && lockedNow
            ? field(
                "Environment variables",
                `<div class="vault-pod-box small muted" data-locked-env="1">${POD_LOCKED_EMOJI} Encrypted at rest — unlock this Pod to view or edit environment variables.</div>`
              )
            : field(
                "Environment variables",
                `<textarea name="env" rows="4" placeholder="KEY=VALUE">${esc(objToKV(p.env || {}))}</textarea>`,
                p.encrypted
                  ? "One KEY=VALUE per line · Encrypted at rest with this Pod's zero-knowledge key"
                  : "One KEY=VALUE per line"
              )
        }
      </div>
      <div data-pane="access" ${activeTab === "access" ? "" : "hidden"}>
        <div class="ssh-access-block" style="margin-bottom:16px">
          <label class="toggle" style="margin-bottom:8px">
            <input type="checkbox" name="ssh_enabled" id="pod-ssh-enabled-cb" ${p.ssh_enabled ? "checked" : ""}>
            <span class="track"></span>
            <span class="label">Enable SSH Access (ProxyCommand)</span>
          </label>
          <div class="small muted" style="margin:2px 0 0 2px">Opt-in native <code>ssh</code> / SFTP / rsync into this Pod over Ratchet's HTTPS ingress — no exposed port 22. Encrypted Pods still require a FIDO2 hardware-key unlock.</div>
          <div id="pod-ssh-hint" hidden></div>
        </div>
        ${isAdmin() ? `
        <label class="toggle" style="margin-bottom:8px">
          <input type="checkbox" name="privileged" ${p.privileged ? "checked" : ""}>
          <span class="track"></span>
          <span class="label">Privileged Pod</span>
        </label>
        <div class="small muted" style="margin:2px 0 14px 2px">
          ${
            isNew
              ? "Privilege is latched at daemon startup; changes require a Control Plane restart."
              : p.privileged !== p.privileged_active
                ? '<b style="color:var(--amber)">Restart required</b> — the change takes effect after a Control Plane restart.'
                : "Changes require a Control Plane restart to take effect."
          }
        </div>` : ""}
        <label class="toggle" style="margin-bottom:8px">
          <input type="checkbox" name="allow_privileged" ${p.allow_privileged_messages ? "checked" : ""}>
          <span class="track"></span>
          <span class="label">Allow messages from privileged pods</span>
        </label>
        ${field(
          "Allowed privileged pod slugs",
          `<input type="text" name="allowed_privileged_pods" value="${escAttr((p.allowed_privileged_pods || []).join(", "))}" placeholder="leave empty to allow any active privileged pod">`,
          "Comma-separated; empty means any active privileged pod"
        )}
      </div>
      <div class="pod-form-footer" data-pod-form-footer ${["general", "runtime", "access"].includes(activeTab) ? "" : "hidden"}>
        <button type="submit" class="btn primary">${isNew ? "Create Pod" : "Save Changes"}</button>
      </div>
    </form>
    ${
      isNew
        ? ""
        : `
      <div data-pane="bots" id="pod-bots-pane" data-pod-id="${escAttr(p.id)}" ${activeTab === "bots" ? "" : "hidden"}>${renderPodBotsPaneHTML(p)}</div>
      <div data-pane="vm" hidden><div class="muted small"><span class="spinner"></span> Loading…</div></div>
      <div data-pane="binaries" hidden><div class="muted small"><span class="spinner"></span> Loading…</div></div>
      ${!p.encrypted ? '<div data-pane="webhooks" hidden><div class="muted small"><span class="spinner"></span> Loading…</div></div>' : ""}
      <div data-pane="skills" hidden><div class="muted small"><span class="spinner"></span> Loading…</div></div>
      <div data-pane="danger" hidden>
        <div class="pod-danger-zone">
          <div class="pod-danger-head"><strong>⚠ Permanently delete ${esc(p.display_name || p.slug)}</strong></div>
          <p class="small muted" style="margin:6px 0 12px">
            Deleting this Pod permanently destroys all of its bots, chat transcripts, schedules, container, isolated network, and its persistent <code>/workspace</code> volume (<code>ratchet-ws-${esc(p.slug)}</code>). This action cannot be undone.
          </p>
          <div style="display:flex; justify-content:flex-end">
            <button type="button" class="btn danger" data-action="delete-pod" data-pod-id="${escAttr(p.id)}" ${p.encrypted ? 'title="Requires hardware security key touch to delete"' : ""}>${p.encrypted ? "🔑 Permanently Delete Pod" : "Permanently Delete Pod"}</button>
          </div>
        </div>
      </div>`
    }`;

  openModal(isNew ? "New Pod" : `Pod · ${esc(p.display_name || p.slug)}`, body, {
    wide: !isNew,
    className: isNew ? "" : "pod-modal",
    onMount: (root) => {
      const encCb = root.querySelector("#pod-encrypted-cb");
      const encOpts = root.querySelector("#pod-encrypt-options");
      if (encCb && encOpts) {
        encCb.addEventListener("change", () => {
          encOpts.hidden = !encCb.checked;
        });
      }
      const sshCb = root.querySelector("#pod-ssh-enabled-cb");
      const slugInp = root.querySelector("#pod-slug-input");
      const sshHintEl = root.querySelector("#pod-ssh-hint");
      const sshSlug = () => String((slugInp && slugInp.value) || "").trim() || String(p.slug || "").trim() || (isNew && slugInp ? String(slugInp.placeholder || "").trim() : "");
      const syncSSHHint = () => {
        if (!sshHintEl) return;
        const enabled = sshCb ? sshCb.checked : Boolean(p.ssh_enabled);
        const slug = sshSlug();
        if (enabled || (!isNew && slug)) {
          sshHintEl.innerHTML = renderSSHHostHint(slug, Boolean(p.encrypted));
          sshHintEl.hidden = false;
        } else {
          sshHintEl.innerHTML = "";
          sshHintEl.hidden = true;
        }
      };
      if (sshCb) sshCb.addEventListener("change", syncSSHHint);
      if (slugInp) slugInp.addEventListener("input", syncSSHHint);
      syncSSHHint();
      const form = root.querySelector("form");
      if (form) {
        form.addEventListener(
          "invalid",
          (ev) => {
            const pane = ev.target.closest("[data-pane]");
            if (pane && pane.hidden) {
              const tabBtn = root.querySelector(`.tab[data-tab="${pane.dataset.pane}"]`);
              if (tabBtn) switchTab(tabBtn);
            }
          },
          true
        );
      }
      if (isNew) {
        const nameInp = root.querySelector("#pod-display-name-input");
        const slugInp = root.querySelector("#pod-slug-input");
        if (nameInp && slugInp) {
          nameInp.addEventListener("input", () => {
            slugInp.placeholder = previewNewPodDefaults(nameInp.value).slugPlaceholder;
            syncSSHHint();
          });
        }

        const dz = root.querySelector("#pod-restore-dropzone");
        const fileInput = root.querySelector("#pod-restore-file");
        const card = root.querySelector("#pod-restore-card");
        const errEl = root.querySelector("#pod-restore-error");
        let recoveryKeyValue = "";
        let autoExpandedRecovery = false;

        const setRestoreError = (msg) => {
          if (!errEl) return;
          if (msg) {
            errEl.textContent = msg;
            errEl.hidden = false;
          } else {
            errEl.textContent = "";
            errEl.hidden = true;
          }
        };

        const hasRecoverySlot = () => {
          const r = newPodRestore;
          if (r.kind !== "fido" || !r.parsedFido) return false;
          const header = r.parsedFido.header;
          const env = header.vault_envelope;
          const hasVaultEnv = Boolean(env && env.sealed_key_b64 && env.public_key_b64);
          if (!hasVaultEnv) return false;
          return Boolean(env.recovery_wrapped_key || (r.keyring && r.keyring.recovery_wrapped_key));
        };

        const maybeAutoExpandRecovery = () => {
          const r = newPodRestore;
          if (autoExpandedRecovery || r.kind !== "fido" || !r.parsedFido || r.useRecovery) return false;
          if (!fido7zDomainMismatch(r.parsedFido.header.rp_id)) return false;
          if (!hasRecoverySlot()) return false;
          r.useRecovery = true;
          autoExpandedRecovery = true;
          return true;
        };

        const renderPodRestoreCard = () => {
          if (!card) return;
          const r = newPodRestore;
          if (!r.file) {
            card.hidden = true;
            card.innerHTML = "";
            return;
          }
          card.hidden = false;
          const isFido = r.kind === "fido";
          const header = isFido && r.parsedFido ? r.parsedFido.header : null;

          let meta = "";
          let recovery = "";
          if (isFido && header) {
            const hasVaultEnv = Boolean(header.vault_envelope && header.vault_envelope.sealed_key_b64 && header.vault_envelope.public_key_b64);
            const mismatch = fido7zDomainMismatch(header.rp_id);
            let unlockSummary;
            if (hasVaultEnv) {
              const credMap = new Map();
              for (const c of header.vault_envelope.credentials || []) if (c && c.credential_id) credMap.set(c.credential_id, c);
              if (r.keyring && r.keyring.public_key_b64 === header.vault_envelope.public_key_b64) {
                for (const c of r.keyring.credentials || []) if (c && c.credential_id) credMap.set(c.credential_id, c);
              }
              const n = credMap.size;
              unlockSummary = `Any enrolled FIDO2 key (${n} key${n === 1 ? "" : "s"}) or Offline Recovery Key`;
            } else {
              unlockSummary = "Single FIDO2 key (legacy v1)";
            }
            meta = `
              <div class="fido-meta-grid" style="margin-top:10px">
                <div><span class="k">Created</span><span class="v">${esc(fmtDate(header.created_at))}</span></div>
                <div><span class="k">RP ID</span><span class="v mono">${esc(header.rp_id)}</span></div>
                <div><span class="k">Unlock</span><span class="v">${esc(unlockSummary)}</span></div>
              </div>`;
            if (hasRecoverySlot()) {
              recovery = `
                <div style="margin-top:10px">
                  <button type="button" class="btn ghost small" id="pod-restore-use-recovery">${r.useRecovery ? "🔑 Use hardware security key instead" : "🔓 Decrypt with Offline Recovery Key instead"}</button>
                </div>
                <div id="pod-restore-recovery-wrap" class="fido-recovery-panel" ${r.useRecovery ? "" : "hidden"}>
                  <input type="password" id="pod-restore-recovery-key" class="mono" autocomplete="off" spellcheck="false" placeholder="RATCHET-RK-XXXX-XXXX-…">
                  ${mismatch ? `<div class="small muted">WebAuthn hardware touch requires RP ID <code>${esc(header.rp_id)}</code> — your Offline Recovery Key is ready to use here.</div>` : ""}
                </div>`;
            }
          }

          card.innerHTML = `
            <div style="display:flex; align-items:center; justify-content:space-between; gap:10px; margin-top:12px; padding:10px 12px; border:1px solid var(--border-strong); border-radius:8px; background:var(--bg-2)">
              <div style="display:flex; align-items:center; gap:10px; min-width:0">
                <div style="font-size:20px">${isFido ? "🔒" : "📦"}</div>
                <div style="min-width:0">
                  <div style="font-weight:600">${isFido ? "Encrypted Pod backup (.7z.fido)" : "Plain Pod backup (.7z)"}</div>
                  <div class="small muted" style="overflow:hidden; text-overflow:ellipsis; white-space:nowrap">${esc(r.file.name)} · ${fmtBytes(r.file.size)}</div>
                </div>
              </div>
              <button type="button" class="btn ghost small" id="pod-restore-clear">× Remove</button>
            </div>
            ${meta}
            ${recovery}
            <div class="small muted" style="margin-top:10px">Restores the Pod backup: <code>/workspace</code> files, all active &amp; archived bots, their configuration, and their chat histories.</div>`;

          const clearBtn = card.querySelector("#pod-restore-clear");
          if (clearBtn) {
            clearBtn.addEventListener("click", () => {
              newPodRestore.file = null;
              newPodRestore.kind = "";
              newPodRestore.parsedFido = null;
              newPodRestore.useRecovery = false;
              autoExpandedRecovery = false;
              recoveryKeyValue = "";
              if (fileInput) fileInput.value = "";
              setRestoreError("");
              renderPodRestoreCard();
              updateRestoreSubmitLabel();
            });
          }
          const useRecoveryBtn = card.querySelector("#pod-restore-use-recovery");
          if (useRecoveryBtn) {
            useRecoveryBtn.addEventListener("click", () => {
              autoExpandedRecovery = true;
              const rk = card.querySelector("#pod-restore-recovery-key");
              if (rk) recoveryKeyValue = rk.value;
              newPodRestore.useRecovery = !newPodRestore.useRecovery;
              renderPodRestoreCard();
              updateRestoreSubmitLabel();
              if (newPodRestore.useRecovery) {
                const rk2 = card.querySelector("#pod-restore-recovery-key");
                if (rk2) rk2.focus();
              }
            });
          }
          const rkInput = card.querySelector("#pod-restore-recovery-key");
          if (rkInput) {
            rkInput.value = recoveryKeyValue;
            rkInput.addEventListener("input", () => {
              recoveryKeyValue = rkInput.value;
            });
          }
        };

        const selectRestoreFile = async (file) => {
          setRestoreError("");
          newPodRestore.file = null;
          newPodRestore.kind = "";
          newPodRestore.parsedFido = null;
          newPodRestore.useRecovery = false;
          autoExpandedRecovery = false;
          recoveryKeyValue = "";
          try {
            const head = new Uint8Array(await file.slice(0, 12).arrayBuffer());
            if (isRfido7zMagic(head)) {
              const parsed = await parseFido7zHeader(file);
              newPodRestore.kind = "fido";
              newPodRestore.parsedFido = parsed;
              newPodRestore.file = file;
              if (encCb && !encCb.checked && vaultReady) {
                encCb.checked = true;
                if (encOpts) encOpts.hidden = false;
              }
            } else if (has7zMagic(head)) {
              newPodRestore.kind = "7z";
              newPodRestore.parsedFido = null;
              newPodRestore.file = file;
            } else {
              throw new Error("Selected file is not a valid .7z or .7z.fido backup archive.");
            }
          } catch (err) {
            newPodRestore.file = null;
            newPodRestore.kind = "";
            newPodRestore.parsedFido = null;
            newPodRestore.useRecovery = false;
            setRestoreError(err.message || String(err));
          }
          maybeAutoExpandRecovery();
          renderPodRestoreCard();
          if (newPodRestore.file && nameInp && slugInp) {
            if (!nameInp.value.trim() && !slugInp.value.trim()) {
              const suggest = suggestPodNameFromArchive(file.name);
              if (suggest) {
                nameInp.value = suggest;
                slugInp.placeholder = previewNewPodDefaults(suggest).slugPlaceholder;
              }
            }
          }
          updateRestoreSubmitLabel();
        };

        if (dz && fileInput) {
          dz.addEventListener("click", () => fileInput.click());
          dz.addEventListener("keydown", (e) => {
            if (e.key === "Enter" || e.key === " ") {
              e.preventDefault();
              fileInput.click();
            }
          });
          fileInput.addEventListener("change", () => {
            if (fileInput.files && fileInput.files[0]) void selectRestoreFile(fileInput.files[0]);
          });
          dz.addEventListener("dragover", (e) => {
            e.preventDefault();
            dz.classList.add("dragover");
          });
          dz.addEventListener("dragleave", () => dz.classList.remove("dragover"));
          dz.addEventListener("drop", (e) => {
            e.preventDefault();
            dz.classList.remove("dragover");
            if (e.dataTransfer && e.dataTransfer.files && e.dataTransfer.files[0]) void selectRestoreFile(e.dataTransfer.files[0]);
          });
        }

        // Best-effort keyring pre-fetch so `navigator.credentials.get` runs
        // synchronously in the submit gesture with the keyring already in RAM.
        (async () => {
          try {
            newPodRestore.keyring = (await api("/api/security/archive-keyring")) || null;
          } catch {
            newPodRestore.keyring = null;
          }
          if (newPodRestore.kind === "fido") {
            maybeAutoExpandRecovery();
            renderPodRestoreCard();
          }
        })();
      } else {
        loadPodVMPane(p.id, root);
        loadPodBinariesPane(p.id, root);
        if (!p.encrypted) loadPodWebhooksPane(p.id, root);
        loadPodSkillsPane(p.id, root);
        window.avatarTV?.paintThumbnails?.();
        paintPodBotsThumbnails();
      }
    },
  });
}

function podBotThumbHTML(b, podId) {
  const headId = normalizeAvatarHead(b.avatar_head);
  return `<span class="bot-avatar-badge sleeping">
    <canvas class="bot-row-avatar ${headId === "cyber" ? "is-pixelated" : ""}" width="${headId === "cyber" ? 80 : 96}" height="${headId === "cyber" ? 80 : 96}" data-bot-id="${escAttr(b.id)}" data-head-id="${escAttr(headId)}" data-avatar-config="${escAttr(b.avatar_config || "")}" data-pod-id="${escAttr(podId || b.pod_id || "")}"></canvas>
  </span>`;
}

function renderPodBotManageRow(b, podId, { archived = false } = {}) {
  const sub = archived
    ? b.description || ""
    : b.description || shortModel(b.model || (state.me && state.me.default_model) || "");
  const openTasks = openTasksOf(b).length;
  const closedTasks = closedTasksOf(b).length;
  const taskCount = openTasks + closedTasks;
  const taskInfo =
    taskCount > 0
      ? `<div class="pod-bot-manage-sub muted small">${taskCount} task${taskCount === 1 ? "" : "s"}${closedTasks > 0 ? ` · ${closedTasks} closed` : ""}</div>`
      : "";
  const actions = archived
    ? `<button type="button" class="btn small primary" data-action="set-bot-archived" data-bot-id="${escAttr(b.id)}" data-archived="0">Restore</button>
       <button type="button" class="btn small danger" data-action="delete-archived-bot" data-bot-id="${escAttr(b.id)}">Delete Permanently</button>`
    : `<button type="button" class="btn small ghost" data-action="pod-bot-open-settings" data-bot-id="${escAttr(b.id)}" data-pod-id="${escAttr(podId)}">⚙ Bot Settings</button>
       <button type="button" class="btn small ghost" data-action="set-bot-archived" data-bot-id="${escAttr(b.id)}" data-archived="1">Archive</button>`;
  return `<div class="pod-bot-manage-row ${archived ? "is-archived" : ""}">
    ${podBotThumbHTML(b, podId)}
    <div class="pod-bot-manage-info">
      <div class="pod-bot-manage-name"><strong>${esc(b.display_name || b.name)}</strong> <span class="muted mono small">@${esc(b.name)}</span>${archived ? ' <span class="pill reaped">Archived</span>' : ""}</div>
      ${sub ? `<div class="pod-bot-manage-sub muted small">${esc(sub)}</div>` : ""}
      ${taskInfo}
    </div>
    <div class="pod-bot-manage-actions">${actions}</div>
  </div>`;
}

function renderPodBotsPaneHTML(pod) {
  if (!pod) return "";
  if (isPodLocked(pod)) {
    return `<div class="pod-bots-locked">
      <div class="pod-bots-locked-note">${POD_LOCKED_EMOJI} Encrypted Pod is locked — unlock this Pod to view or manage its active and archived bots.</div>
      <button type="button" class="btn small primary" data-action="open-unlock-pod" data-pod-id="${escAttr(pod.id)}">${POD_UNLOCKED_EMOJI} Unlock Pod</button>
    </div>`;
  }
  const active = activePodBots(pod);
  const archived = archivedPodBots(pod);
  return `
    <div class="pod-bots-section">
      <div class="pod-bots-section-head">
        <strong>Active Bots (${active.length})</strong>
        <button type="button" class="btn small ghost" data-action="new-bot" data-pod-id="${escAttr(pod.id)}">+ New Bot</button>
      </div>
      ${
        active.length === 0
          ? '<div class="pod-bots-empty muted small">No active bots in this Pod. Create a new bot or restore an archived bot below.</div>'
          : `<div class="pod-bots-list">${active.map((b) => renderPodBotManageRow(b, pod.id)).join("")}</div>`
      }
    </div>
    <div class="pod-bots-section is-archived">
      <div class="pod-bots-section-head">
        <strong>Archived Bots (${archived.length})</strong>
      </div>
      <div class="pod-bots-section-hint muted small">Archived bots are hidden from the sidebar and paused from turns/schedules. Only archived bots can be permanently deleted.</div>
      ${
        archived.length === 0
          ? '<div class="pod-bots-empty muted small">No archived bots.</div>'
          : `<div class="pod-bots-list">${archived.map((b) => renderPodBotManageRow(b, pod.id, { archived: true })).join("")}</div>`
      }
    </div>`;
}

function paintPodBotsThumbnails() {
  const pane = $("#pod-bots-pane");
  const tv = window.avatarTV;
  if (!pane || !tv || typeof tv.getStaticAvatarDataURL !== "function") return;
  for (const cv of pane.querySelectorAll("canvas.bot-row-avatar")) {
    const head = cv.dataset.headId || "ratchet";
    let url = "";
    try {
      url = tv.getStaticAvatarDataURL(head, cv.dataset.avatarConfig || "");
    } catch {
      url = "";
    }
    if (!url) continue;
    const img = new Image();
    img.onload = () => {
      if (!cv.isConnected) return;
      const ctx = cv.getContext("2d");
      if (!ctx) return;
      ctx.imageSmoothingEnabled = head !== "cyber";
      ctx.clearRect(0, 0, cv.width, cv.height);
      ctx.drawImage(img, 0, 0, cv.width, cv.height);
    };
    img.src = url;
  }
}

function refreshOpenPodBotsPane() {
  const pane = $("#pod-bots-pane");
  if (!pane) return;
  const pod = state.pods.find((p) => p.id === pane.dataset.podId);
  if (!pod) return;
  pane.innerHTML = renderPodBotsPaneHTML(pod);
  window.avatarTV?.paintThumbnails?.();
  paintPodBotsThumbnails();
}

async function loadPodVMPane(podId, root) {
  const pane = root.querySelector('[data-pane="vm"]');
  if (!pane) return;
  try {
    const vm = await api(`/api/pods/${podId}/top`);
    const rows = podTopFilteredSorted(vm, { sort: "cpu", showInit: false, filter: "" });
    const hiddenSys = ((vm && vm.processes) || []).filter(isSystemProc).length;
    const isLocked = vm.state === "locked" || vm.locked;
    const tableBody = isLocked
      ? `<tr><td colspan="10"><div class="pod-top-sleep">${POD_LOCKED_EMOJI} Encrypted workspace is locked — volume key is not in Control Plane RAM.</div></td></tr>`
      : vm.state === "reaped"
        ? `<tr><td colspan="10"><div class="pod-top-sleep">${vm.encrypted ? `${POD_UNLOCKED_EMOJI} Encrypted workspace unlocked in RAM (auto-locks ${esc(fmtRelativeUntil(vm.unlocked_until))}) — ` : ""}Container is stopped (0 CPU, 0 RAM). It will boot automatically on the next sandbox tool call.</div></td></tr>`
        : renderPodTopRows(rows, vm, podId, true);
    const lockActionBtn = vm.encrypted
      ? isLocked
        ? `<button type="button" class="btn primary" data-action="open-unlock-pod" data-pod-id="${escAttr(podId)}">${POD_UNLOCKED_EMOJI} Unlock Pod</button>`
        : `<button type="button" class="btn danger" data-action="lock-pod" data-pod-id="${escAttr(podId)}" title="Wipe volume key from RAM and tear down container immediately">${POD_LOCKED_EMOJI} Lock Pod</button>`
      : "";
    pane.innerHTML = `
      <div class="vm-pane-summary">${renderPodTopGauges(vm)}</div>
      ${vm.state !== "reaped" && !isLocked && hiddenSys > 0 ? `<div class="muted small" style="margin-top:8px">${hiddenSys} system proc${hiddenSys === 1 ? "" : "s"} hidden (open Live Top to inspect init/idle)</div>` : ""}
      <div class="pod-top-table-wrap" style="margin-top:8px">
        <table class="pod-top-table">${podTopTableHead(true)}<tbody>${tableBody}</tbody></table>
      </div>
      <div style="display:flex; gap:8px; margin-top:12px; flex-wrap:wrap">
        <button type="button" class="btn" data-action="open-pod-top" data-pod-id="${escAttr(podId)}">Open Live Top</button>
        ${lockActionBtn}
        ${
          vm.encrypted
            ? `<button type="button" class="btn" data-action="pod-export-workspace" data-pod-id="${escAttr(podId)}">🔒 Export Pod (.7z.fido)</button>
               <button type="button" class="btn" data-action="open-decrypt-archive">🔓 Decrypt .7z.fido…</button>`
            : `<button type="button" class="btn" data-action="pod-export-workspace" data-pod-id="${escAttr(podId)}">⬇ Export Pod (.7z)</button>`
        }
        ${!isLocked ? `<button type="button" class="btn danger" data-action="reset-vm" data-pod-id="${escAttr(podId)}" title="Stop and remove the ephemeral Pod container (preserves /workspace volume)">Reset Container</button>` : ""}
      </div>`;
  } catch (e) {
    pane.innerHTML = `<div class="muted small">${esc(e.message)}</div>`;
  }
}

// ---------------------------------------------------------------------------
// 9a2. Pod Binaries pane (mise toolchains + PATH scan)
// ---------------------------------------------------------------------------

const podBinariesUI = {
  podId: null,
  data: null,
  query: "",
  origin: "all", // all | mise | workspace | local | system
  dirFilter: "",
  showAllSystem: false,
};

async function loadPodBinariesPane(podId, root, opts = {}) {
  const pane = root.querySelector('[data-pane="binaries"]');
  if (!pane) return;
  const pod = state.pods.find((x) => x.id === podId);

  // Reset filter state when the Pod changes; preserve it across refreshes of the same Pod.
  if (podBinariesUI.podId !== podId) {
    podBinariesUI.podId = podId;
    podBinariesUI.data = null;
    podBinariesUI.query = "";
    podBinariesUI.origin = "all";
    podBinariesUI.dirFilter = "";
    podBinariesUI.showAllSystem = false;
  }

  // Locked (encrypted) Pod: render the locked card without a round-trip.
  if (!opts.wake && isPodLocked(pod)) {
    pane.innerHTML = renderBinariesLocked(podId);
    return;
  }

  try {
    if (opts.wake) {
      pane.innerHTML = `<div class="muted small"><span class="spinner"></span> Starting container & scanning PATH / mise binaries…</div>`;
    }
    const res = await api(`/api/pods/${encodeURIComponent(podId)}/binaries${opts.wake ? "?wake=1" : ""}`);
    if (res && res.locked) {
      pane.innerHTML = renderBinariesLocked(podId);
      return;
    }
    if (!res || !res.active) {
      pane.innerHTML = renderBinariesStopped(podId);
      return;
    }
    podBinariesUI.data = res;
    renderBinariesPane(pane, podId, res);
  } catch (e) {
    pane.innerHTML = isPodLocked(pod) ? renderBinariesLocked(podId) : `<div class="muted small">${esc(e.message)}</div>`;
  }
}

function renderBinariesLocked(podId) {
  return `
    <div class="pod-top-sleep">
      <div>🔒 Encrypted workspace is locked — unlock it to inspect installed binaries and mise toolchains.</div>
      <div style="margin-top:10px">
        <button type="button" class="btn small primary" data-action="open-unlock-pod" data-pod-id="${escAttr(podId)}">🔓 Unlock Pod</button>
      </div>
    </div>`;
}

function renderBinariesStopped(podId) {
  return `
    <div class="pod-top-sleep">
      <div>Container is currently stopped (0 CPU, 0 RAM). Start it to scan all binaries across mise, workspace bin directories, and system PATH.</div>
      <div style="margin-top:10px; display:flex; gap:8px; justify-content:center; flex-wrap:wrap">
        <button type="button" class="btn small primary" data-action="binaries-wake" data-pod-id="${escAttr(podId)}">▶ Start Container & Scan</button>
        <button type="button" class="btn small" data-action="binaries-refresh" data-pod-id="${escAttr(podId)}">↻ Refresh</button>
      </div>
    </div>`;
}

function countBinariesByOrigin(binaries) {
  const counts = { mise: 0, workspace: 0, local: 0, system: 0 };
  for (const b of binaries || []) {
    counts[b.origin] = (counts[b.origin] || 0) + 1;
  }
  return counts;
}

function renderBinariesControls(res, podId) {
  const binaries = res.binaries || [];
  const total = binaries.length;
  const counts = countBinariesByOrigin(binaries);
  const chip = (origin, label, n) =>
    `<button type="button" class="binaries-chip ${podBinariesUI.origin === origin ? "active" : ""}" data-action="binaries-set-origin" data-origin="${escAttr(origin)}">${esc(label)} (${n})</button>`;
  return `
    <div class="binaries-controls">
      <input type="search" id="pod-binaries-search" placeholder="Filter binaries by name, path, or mise tool (e.g. docker, rg, node)…">
      <div class="binaries-chips">
        ${chip("all", "All", total)}
        ${chip("mise", "mise", counts.mise)}
        ${chip("workspace", "Workspace PATH", counts.workspace)}
        ${chip("local", "/usr/local", counts.local)}
        ${chip("system", "System", counts.system)}
      </div>
      <button type="button" class="btn small" data-action="binaries-refresh" data-pod-id="${escAttr(podId)}">↻ Refresh</button>
    </div>`;
}

function renderBinariesMiseStrip(res) {
  const tools = res.mise_tools || [];
  if (tools.length === 0) {
    if ((podBinariesUI.origin === "all" || podBinariesUI.origin === "mise") && !podBinariesUI.query) {
      return `<div class="muted small" style="margin-bottom:10px">No mise tools installed yet — install persistent tools with "mise use -g &lt;tool&gt;@latest" (e.g. docker-cli).</div>`;
    }
    return "";
  }
  const pills = tools
    .map((t) => {
      const binList = (t.binaries || []).join(", ") || "—";
      const tip = `binaries: ${binList}\ninstall: ${t.install_path || "—"}`;
      return `<button type="button" class="binaries-mise-pill ${t.active ? "" : "inactive"}" data-action="binaries-filter-query" data-query="${escAttr(t.name)}" title="${escAttr(tip)}"><span class="mise-dot"></span>${esc(t.name)}@${esc(t.version || "?")}</button>`;
    })
    .join("");
  return `
    <div class="binaries-mise-box">
      <div class="binaries-mise-head">mise toolchains (${tools.length})</div>
      <div class="binaries-mise-pills">${pills}</div>
    </div>`;
}

function binOriginBadge(origin) {
  const o = String(origin || "");
  const label = o === "local" ? "/usr/local" : o === "workspace" ? "workspace" : o === "mise" ? "mise" : o === "system" ? "system" : (o || "?");
  const cls = o === "local" ? "local" : o === "workspace" ? "workspace" : o === "mise" ? "mise" : "system";
  return `<span class="bin-origin-badge ${escAttr(cls)}">${esc(label)}</span>`;
}

function renderBinariesPathBox(res) {
  const dirs = res.path_dirs || [];
  const existingCount = dirs.filter((d) => d.exists).length;
  const rows = dirs
    .map((d, i) => {
      const idx = i + 1;
      const full = d.path || "";
      const short = full.startsWith("/workspace/home") ? "~" + full.slice("/workspace/home".length) : full;
      const countLabel = d.exists ? `${d.count} bin${d.count === 1 ? "" : "s"}` : "(not created)";
      const inner = `
        <span class="binaries-path-idx">${idx}.</span>
        <span class="binaries-path-path" title="${escAttr(full)}">${esc(short)}</span>
        ${binOriginBadge(d.origin)}
        <span class="binaries-path-count">${esc(countLabel)}</span>`;
      if (!d.exists) return `<div class="binaries-path-item is-missing">${inner}</div>`;
      return `<button type="button" class="binaries-path-item" data-action="binaries-set-dir" data-dir="${escAttr(full)}" title="${escAttr(full)}">${inner}</button>`;
    })
    .join("");
  return `
    <details class="binaries-path-box">
      <summary>Effective PATH order (${existingCount}/${dirs.length} directories active)</summary>
      <div class="binaries-path-list">${rows}</div>
    </details>`;
}

function renderBinSourceBadge(b) {
  const origin = String(b.origin || "");
  if (origin === "mise") {
    const tool = b.tool ? `<span class="bin-origin-badge mise-tool">${esc(b.tool)}@${esc(b.version || "?")}</span>` : "";
    return `<span class="bin-origin-badge mise">mise</span>${tool}`;
  }
  return binOriginBadge(origin);
}

function renderBinPathCell(b) {
  const real = b.real_path && b.real_path !== b.path ? ` <span class="bin-real-path">→ ${esc(b.real_path)}</span>` : "";
  return `<td title="${escAttr(b.path)}"><span class="bin-path">${esc(b.path)}</span>${real}</td>`;
}

function renderBinariesTable(data) {
  const binaries = data.binaries || [];
  const q = String(podBinariesUI.query || "").toLowerCase().trim();
  const origin = podBinariesUI.origin;
  const dirFilter = podBinariesUI.dirFilter;

  let rows = binaries.filter((b) => {
    if (origin !== "all" && b.origin !== origin) return false;
    if (dirFilter && b.dir !== dirFilter) return false;
    if (q) {
      const hay = [b.name, b.path, b.real_path, b.tool, b.version]
        .map((x) => String(x || "").toLowerCase())
        .join("\n");
      if (!hay.includes(q)) return false;
    }
    return true;
  });

  // Order custom binaries first in the default unfiltered "all" view (mise →
  // workspace → local → system), alphabetical within each origin.
  const priority = { mise: 0, workspace: 1, local: 2, system: 3 };
  rows = [...rows].sort((a, b) => {
    const pa = priority[a.origin] ?? 9;
    const pb = priority[b.origin] ?? 9;
    if (pa !== pb) return pa - pb;
    return String(a.name || "").localeCompare(String(b.name || ""));
  });

  const defaultAllView = origin === "all" && !q && !dirFilter;
  const systemViewCap = origin === "system" && !q && !podBinariesUI.showAllSystem;
  let matchingSystemCount = 0;
  let cappedSystemRows = false;
  if (defaultAllView || systemViewCap) {
    const sys = rows.filter((b) => b.origin === "system");
    matchingSystemCount = sys.length;
    if (sys.length > 150) {
      cappedSystemRows = true;
      const keep = new Set(sys.slice(0, 150).map((b) => b.path + "\u0000" + b.name));
      rows = rows.filter((b) => b.origin !== "system" || keep.has(b.path + "\u0000" + b.name));
    }
  }

  let cappedMax = false;
  if (rows.length > 1000) {
    rows = rows.slice(0, 1000);
    cappedMax = true;
  }

  const thead = `<thead><tr><th>Binary</th><th>Source</th><th>Path</th><th class="num-col">Size</th></tr></thead>`;
  let bodyRows = rows
    .map((b) => {
      const shadow =
        b.shadowed && b.shadowed.length
          ? `<span class="bin-shadow-badge" title="Overrides: ${escAttr((b.shadowed || []).join(", "))}">shadows ${b.shadowed.length}</span>`
          : "";
      const nameCell = `<td><span class="bin-name">${esc(b.name)}</span>${shadow}</td>`;
      const sourceCell = `<td>${renderBinSourceBadge(b)}</td>`;
      const pathCell = renderBinPathCell(b);
      const sizeCell = `<td class="num-cell bin-size">${b.size > 0 ? fmtBytes(b.size) : "—"}</td>`;
      return `<tr>${nameCell}${sourceCell}${pathCell}${sizeCell}</tr>`;
    })
    .join("");

  if (cappedSystemRows) {
    bodyRows += `<tr><td colspan="4" class="muted small" style="padding:10px; text-align:center"><button type="button" class="btn small ghost" data-action="binaries-show-all-system">Show all ${matchingSystemCount} system binaries</button></td></tr>`;
  }
  if (!rows.length && !cappedSystemRows) {
    bodyRows = `<tr><td colspan="4" class="muted small" style="padding:10px; text-align:center">No matching binaries.</td></tr>`;
  }

  return `
    <div class="pod-top-table-wrap binaries-table-wrap">
      <table class="pod-top-table">${thead}<tbody>${bodyRows}</tbody></table>
    </div>
    ${cappedMax ? `<div class="binaries-note muted">Showing first 1,000 matching binaries — refine your search to narrow results.</div>` : ""}
    ${data.truncated ? `<div class="binaries-note muted">Output capped at 5,000 executables.</div>` : ""}`;
}

function renderBinariesPane(pane, podId, res) {
  pane.innerHTML = `
    <div id="pod-binaries-head">
      ${renderBinariesControls(res, podId)}
      <div id="pod-binaries-mise">${renderBinariesMiseStrip(res)}</div>
      ${renderBinariesPathBox(res)}
      <div id="pod-binaries-dirfilter"></div>
    </div>
    <div id="pod-binaries-results"></div>`;
  const search = pane.querySelector("#pod-binaries-search");
  if (search) {
    search.value = podBinariesUI.query;
    search.addEventListener("input", () => {
      podBinariesUI.query = search.value;
      renderBinariesResults();
    });
  }
  renderBinariesResults();
}

function renderBinariesResults() {
  const root = $("#modal-root");
  const results = root && root.querySelector("#pod-binaries-results");
  if (!results) return;

  (root.querySelectorAll(".binaries-chip") || []).forEach((c) => {
    c.classList.toggle("active", c.dataset.origin === podBinariesUI.origin);
  });

  const mise = root.querySelector("#pod-binaries-mise");
  if (mise && podBinariesUI.data) mise.innerHTML = renderBinariesMiseStrip(podBinariesUI.data);

  const dirSlot = root.querySelector("#pod-binaries-dirfilter");
  if (dirSlot) {
    dirSlot.innerHTML = podBinariesUI.dirFilter
      ? `<span class="binaries-active-filter">Dir: ${esc(podBinariesUI.dirFilter)} <button type="button" data-action="binaries-clear-dir" title="Clear directory filter">×</button></span>`
      : "";
  }

  if (podBinariesUI.data) results.innerHTML = renderBinariesTable(podBinariesUI.data);
}

// ---------------------------------------------------------------------------
// 9b. Pod Top (live htop-style process monitor)
// ---------------------------------------------------------------------------

const podTop = {
  podId: null,
  timer: null,
  paused: false,
  inflight: false,
  filter: "",
  sort: "cpu", // cpu | mem | rss | time | pid
  showInit: false,
  vm: null,
};

function stopPodTopPolling() {
  if (podTop.timer) {
    clearInterval(podTop.timer);
    podTop.timer = null;
  }
  podTop.podId = null;
  podTop.inflight = false;
}

function fmtTimePlus(sec) {
  const s = Number(sec) || 0;
  const m = Math.floor(s / 60);
  const secs = Math.floor(s % 60);
  const cs = Math.floor((s * 100) % 100);
  return `${m}:${String(secs).padStart(2, "0")}.${String(cs).padStart(2, "0")}`;
}

function processStateBadge(st) {
  const s = String(st || "S").toUpperCase();
  if (s === "R") return `<span class="proc-state R">R</span>`;
  if (s === "D") return `<span class="proc-state D">D</span>`;
  if (s === "Z") return `<span class="proc-state Z">Z</span>`;
  return `<span class="proc-state dim">${esc(s || "S")}</span>`;
}

function podTopTableHead(showActions = true) {
  return `<thead><tr><th>PID</th><th>USER</th><th>S</th><th class="num-col">CPU%</th><th class="num-col">MEM%</th><th class="num-col">RSS</th><th class="num-col">TIME+</th><th class="num-col">THR</th><th>COMMAND</th>${showActions ? "<th>ACTION</th>" : ""}</tr></thead>`;
}

function isSystemProc(p) {
  if (!p) return false;
  if (p.pid === 1) return true;
  const c = String(p.command || "").trim().replace(/\s+/g, " ");
  if (!c) return false;
  if (c === "sleep infinity" || c === "/bin/sleep infinity" || c === "/usr/bin/sleep infinity") return true;
  if (c === "[docker-init]" || c === "[tini]" || c === "[sleep]" || c === "[gocryptfs]") return true;
  if (/^(?:\/sbin\/)?docker-init(?:\s|$)/.test(c) || /^\/dev\/init(?:\s|$)/.test(c)) return true;
  if (/^(?:\/usr\/bin\/)?gocryptfs(?:\s|$)/.test(c) || c.includes("/var/lib/ratchet-cipher")) return true;
  if (/^(?:\/usr\/bin\/|\/bin\/)?logger\s+(?:.*\s)?(?:-t\s*|--tag(?:=|\s+))gocryptfs(?:-|\s|$)/.test(c)) return true;
  if (/^(?:\/usr\/bin\/)?tini(?:\s+--)?$/.test(c) || /^(?:\/usr\/bin\/)?tini\s+.*(?:\s|\/)sleep infinity$/.test(c)) return true;
  return false;
}

function podTopFilteredSorted(vm, pt) {
  let procs = (vm && vm.processes) || [];
  if (!pt.showInit) {
    procs = procs.filter((p) => !isSystemProc(p));
  }
  if (pt.filter) {
    const q = String(pt.filter).toLowerCase();
    procs = procs.filter(
      (p) =>
        String(p.command || "").toLowerCase().includes(q) ||
        String(p.pid ?? "").includes(q) ||
        String(p.user || "").toLowerCase().includes(q) ||
        String(p.proc_id || "").toLowerCase().includes(q)
    );
  }
  const key =
    {
      cpu: (p) => Number(p.cpu_percent) || 0,
      mem: (p) => Number(p.mem_percent) || 0,
      rss: (p) => Number(p.rss_bytes) || 0,
      time: (p) => Number(p.cpu_time_sec) || 0,
      pid: (p) => Number(p.pid) || 0,
    }[pt.sort] || ((p) => Number(p.cpu_percent) || 0);
  return [...procs].sort((a, b) => key(b) - key(a));
}

function renderPodTopRows(procs, vm, podId, showActions = true) {
  if (!procs || !procs.length) {
    return `<tr><td colspan="${showActions ? 10 : 9}" class="muted small" style="padding:10px">No processes.</td></tr>`;
  }
  return procs
    .map((p) => {
      const pid = p.pid ?? "—";
      const killable = !isSystemProc(p) && p.running !== false;
      const cpu = Number(p.cpu_percent) || 0;
      const mem = Number(p.mem_percent) || 0;
      const rss = fmtBytes(p.rss_bytes ?? 0);
      const time = fmtTimePlus(p.cpu_time_sec ?? 0);
      const thr = p.threads || 1;
      const meterW = Math.min(100, Math.max(0, cpu));
      const user = esc(p.user || "?");
      const rawCmd = String(p.command || "");
      const cmd = esc(rawCmd);
      const procChip = p.proc_id ? `<span class="proc-id-chip" title="${escAttr(p.proc_id)}">${esc(p.proc_id)}</span>` : "";
      let actionCell = "";
      if (showActions) {
        actionCell = `<td class="action-cell">${
          killable
            ? `<div class="action-btns">
                 <button type="button" class="btn small danger kill-btn" data-action="kill-pod-pid" data-pid="${pid}" data-pod-id="${escAttr(podId)}" data-signal="TERM" title="SIGTERM (Shift+click for SIGKILL)">Kill</button>
                 <button type="button" class="btn small ghost kill-btn" data-action="kill-pod-pid" data-pid="${pid}" data-pod-id="${escAttr(podId)}" data-signal="KILL" title="SIGKILL">Force</button>
               </div>`
            : `<span class="muted small">—</span>`
        }</td>`;
      }
      return `<tr>
        <td class="mono">${pid}</td>
        <td class="user-cell" title="${user}">${user}</td>
        <td>${processStateBadge(p.state)}</td>
        <td class="cpu-cell"><span class="cpu-meter" style="width:${meterW}%"></span><span class="cpu-val">${cpu.toFixed(1)}%</span></td>
        <td class="num-cell">${mem.toFixed(1)}%</td>
        <td class="mono num-cell">${esc(rss)}</td>
        <td class="mono num-cell">${esc(time)}</td>
        <td class="mono num-cell">${thr}</td>
        <td class="cmd-cell" title="${escAttr(rawCmd)}">${procChip}<span class="cmd">${cmd}</span></td>
        ${actionCell}
      </tr>`;
    })
    .join("");
}

function renderPodTopGauges(vm) {
  const s = vm.state || "reaped";
  const stateCls = s === "idle_grace" ? "idle" : s;
  const cpu = Number(vm.cpu_percent) || 0;
  const cpuLimit = Number(vm.cpu_limit) || 0;
  const cores = vm.cpu_cores || 0;
  const capCores = cpuLimit > 0 ? cpuLimit : Math.max(1, cores);
  const cpuFill = Math.min(100, cpu / capCores);
  const cpuCapLabel = cpuLimit > 0 ? `/ ${(cpuLimit * 100).toFixed(0)}% (${cpuLimit} CPU${cpuLimit === 1 ? "" : "s"})` : cores ? `${cores} cores` : "";
  const memBytes = Number(vm.memory_bytes) || 0;
  const memLimit = Number(vm.memory_limit_bytes) || (vm.memory_limit_mb ? Number(vm.memory_limit_mb) * 1024 * 1024 : 0);
  const memPct = memLimit > 0 ? Math.min(100, (memBytes / memLimit) * 100) : 0;
  const memLabel = memLimit > 0 ? `${fmtBytes(memBytes)} / ${fmtBytes(memLimit)}` : `${fmtBytes(memBytes)}${s === "reaped" ? " / unlimited" : ""}`;
  return `
    <div class="pod-top-gauges">
      <div class="top-stat"><span class="top-stat-label">State</span><span class="pill ${esc(stateCls)}">${esc(s)}</span></div>
      <div class="top-stat"><span class="top-stat-label">Container</span><span class="mono small">${esc(vm.container_name || "—")}</span></div>
      <div class="top-stat"><span class="top-stat-label">Active turns</span><span>${vm.active_turns ?? 0}</span></div>
      <div class="top-stat"><span class="top-stat-label">User procs</span><span>${vm.user_procs ?? 0}</span></div>
      <div class="top-gauge">
        <div class="top-gauge-head"><span>CPU</span><span class="mono">${cpu.toFixed(1)}% ${esc(cpuCapLabel)}</span></div>
        <div class="top-gauge-track"><div class="top-gauge-fill cpu" style="width:${cpuFill}%"></div></div>
      </div>
      <div class="top-gauge">
        <div class="top-gauge-head"><span>MEM</span><span class="mono">${esc(memLabel)}</span></div>
        <div class="top-gauge-track"><div class="top-gauge-fill mem" style="width:${memPct}%"></div></div>
      </div>
    </div>`;
}

function openPodTopModal(podId) {
  const pod = state.pods.find((p) => p.id === podId);
  if (!pod) return;
  stopPodTopPolling();
  podTop.paused = false;
  podTop.sort = "cpu";
  podTop.showInit = false;
  podTop.filter = "";
  podTop.vm = pod.vm_status || null;

  const sortBtn = (key, label) =>
    `<button type="button" class="btn small ${podTop.sort === key ? "primary" : "ghost"}" data-action="pod-top-sort" data-sort="${key}">${label}</button>`;

  const body = `
    <div id="pod-top-gauges"><div class="muted small"><span class="spinner"></span> Loading…</div></div>
    <div class="pod-top-controls">
      <span class="pod-top-live" id="pod-top-live"><span class="lamp-dot"></span> Live (2s)</span>
      <button type="button" class="btn small" id="pod-top-pause-btn" data-action="pod-top-pause">⏸ Pause</button>
      <input type="text" id="pod-top-filter" class="pod-top-filter" placeholder="Filter command / PID / user…" value="" />
      <div class="pod-top-sorts">
        ${sortBtn("cpu", "CPU%")}
        ${sortBtn("mem", "MEM%")}
        ${sortBtn("rss", "RSS")}
        ${sortBtn("time", "TIME+")}
        ${sortBtn("pid", "PID")}
      </div>
      <label class="pod-top-init-toggle"><input type="checkbox" id="pod-top-show-init" ${podTop.showInit ? "checked" : ""}> Show init/idle</label>
      <button type="button" class="btn small" data-action="pod-top-refresh">↻ Refresh</button>
      ${
        pod.encrypted
          ? isPodLocked(pod)
            ? `<button type="button" class="btn small primary" data-action="open-unlock-pod" data-pod-id="${escAttr(podId)}">${POD_UNLOCKED_EMOJI} Unlock Pod</button>`
            : `<button type="button" class="btn small danger" data-action="lock-pod" data-pod-id="${escAttr(podId)}" title="Wipe volume key from RAM and tear down container">${POD_LOCKED_EMOJI} Lock Pod</button>`
          : ""
      }
      <button type="button" class="btn small danger" data-action="reset-vm" data-pod-id="${escAttr(podId)}" title="Stop and remove the ephemeral Pod container (preserves /workspace volume)">Reset Container</button>
    </div>
    <div class="pod-top-note" id="pod-top-note"></div>
    <div class="pod-top-table-wrap">
      <table class="pod-top-table">${podTopTableHead(true)}<tbody id="pod-top-tbody"></tbody></table>
    </div>`;

  openModal(`Pod Top · ${esc(pod.display_name || pod.slug)}`, body, {
    wide: true,
    className: "pod-top-modal",
    onMount: (root) => {
      // Set podId here (after openModal's own stopPodTopPolling cleanup) so the
      // polling interval's podId guard stays valid.
      podTop.podId = podId;
      wirePodTopControls(podId, root);
      if (podTop.vm) renderPodTopUI();
      fetchPodTop(podId);
      podTop.timer = setInterval(() => {
        if (!podTop.paused && podTop.podId === podId) fetchPodTop(podId);
      }, 2000);
    },
  });
}

function wirePodTopControls(podId, root) {
  const filter = root.querySelector("#pod-top-filter");
  if (filter) {
    filter.addEventListener("input", () => {
      podTop.filter = filter.value;
      renderPodTopTableOnly();
    });
  }
  const showInit = root.querySelector("#pod-top-show-init");
  if (showInit) {
    showInit.addEventListener("change", () => {
      podTop.showInit = showInit.checked;
      renderPodTopTableOnly();
    });
  }
}

async function fetchPodTop(podId) {
  if (podTop.inflight) return;
  podTop.inflight = true;
  try {
    const vm = await api(`/api/pods/${podId}/top`);
    podTop.vm = vm;
    const pod = state.pods.find((p) => p.id === podId);
    if (pod) pod.vm_status = vm;
    renderSidebar();
    renderPodTopUI();
  } catch (e) {
    const note = $("#pod-top-note");
    if (note) note.innerHTML = `<span class="muted small">${esc(e.message)}</span>`;
  } finally {
    podTop.inflight = false;
  }
}

function renderPodTopUI() {
  const vm = podTop.vm;
  if (!vm) return;
  const gauges = $("#pod-top-gauges");
  if (gauges) gauges.innerHTML = renderPodTopGauges(vm);
  const live = $("#pod-top-live");
  if (live) live.innerHTML = podTop.paused ? `<span class="lamp-dot paused"></span> Paused` : `<span class="lamp-dot"></span> Live (2s)`;
  const pauseBtn = $("#pod-top-pause-btn");
  if (pauseBtn) pauseBtn.textContent = podTop.paused ? "▶ Live (2s)" : "⏸ Pause";
  renderPodTopTableOnly();
}

function renderPodTopTableOnly() {
  const vm = podTop.vm;
  if (!vm) return;
  const tbody = $("#pod-top-tbody");
  const note = $("#pod-top-note");
  if (vm.state === "locked" || vm.locked) {
    if (tbody) {
      tbody.innerHTML = `<tr><td colspan="10"><div class="pod-top-sleep">${POD_LOCKED_EMOJI} Encrypted workspace is locked — volume key is not in Control Plane RAM. <button type="button" class="btn small primary" style="margin-left:10px" data-action="open-unlock-pod" data-pod-id="${escAttr(podTop.podId)}">${POD_UNLOCKED_EMOJI} Unlock Pod</button></div></td></tr>`;
    }
    if (note) note.innerHTML = "";
    return;
  }
  if (vm.state === "reaped") {
    const encPrefix = vm.encrypted ? `${POD_UNLOCKED_EMOJI} Encrypted workspace unlocked in RAM (auto-locks ${esc(fmtRelativeUntil(vm.unlocked_until))}) — ` : "";
    if (tbody) tbody.innerHTML = `<tr><td colspan="10"><div class="pod-top-sleep">${encPrefix}Container is stopped — 0 CPU, 0 RAM. It will boot automatically on the next sandbox tool call.</div></td></tr>`;
    if (note) note.innerHTML = "";
    return;
  }
  const all = vm.processes || [];
  const systemHidden = podTop.showInit ? 0 : all.filter(isSystemProc).length;
  const filtered = podTopFilteredSorted(vm, podTop);
  if (tbody) tbody.innerHTML = renderPodTopRows(filtered, vm, podTop.podId, true);
  if (note) note.innerHTML = systemHidden > 0 ? `<span class="muted small">${systemHidden} system proc${systemHidden === 1 ? "" : "s"} hidden</span>` : "";
}

async function killPodPid(el, pid, signal) {
  const podId = el.dataset.podId || podTop.podId;
  if (!podId) return;
  const force = signal === "KILL";
  if (force && !confirm(`Force KILL PID ${pid}?`)) return;
  try {
    const vm = await api(`/api/pods/${podId}/processes/${pid}/kill`, { method: "POST", body: { signal } });
    if (podTop.podId === podId) {
      podTop.vm = vm;
      renderPodTopUI();
    }
    const pod = state.pods.find((p) => p.id === podId);
    if (pod) pod.vm_status = vm;
    renderSidebar();
    const modalRoot = $("#modal-root");
    if (modalRoot && modalRoot.querySelector('[data-pane="vm"]')) {
      loadPodVMPane(podId, modalRoot);
    }
    toast(`${force ? "Force killed" : "Sent TERM to"} PID ${pid}`, "ok");
  } catch (e) {
    toast(e.message, "error");
  }
}

function botOptions(podId) {
  const pod = state.pods.find((p) => p.id === podId);
  return (pod ? pod.bots || [] : [])
    .map((b) => `<option value="${escAttr(b.id)}">${esc(b.display_name || b.name)}</option>`)
    .join("");
}
function botNameById(id) {
  const b = findBot(id);
  return b ? b.display_name || b.name : "?";
}
function webhookURL(slug) {
  return `${location.origin}/api/webhooks/${slug}`;
}

async function loadPodWebhooksPane(podId, root) {
  const pane = root.querySelector('[data-pane="webhooks"]');
  if (!pane) return;
  const pod = state.pods.find((x) => x.id === podId);
  if (pod && pod.encrypted) {
    pane.innerHTML = '<div class="muted small">Incoming webhooks are disabled for encrypted Pods.</div>';
    return;
  }
  try {
    const whs = await api(`/api/pods/${podId}/webhooks`);
    pane.innerHTML = `
      <form data-form="webhook" data-pod-id="${escAttr(podId)}" style="margin-bottom:16px">
        <div class="field-row">
          ${field("Target bot", `<select name="target_bot_id">${botOptions(podId)}</select>`)}
          ${field("Secret mode", `<select name="secret_mode"><option value="bearer">Bearer token</option><option value="hmac_sha256">HMAC-SHA256</option></select>`)}
        </div>
        <div class="field-row">
          ${field("Slug", `<input type="text" name="slug" placeholder="github">`)}
          ${field("Secret value", `<input type="text" name="secret_value" placeholder="auto-generated if empty">`)}
        </div>
        ${field("Prompt template", `<textarea name="prompt_template" rows="2" placeholder="Webhook payload:\n{{body}}"></textarea>`)}
        <button type="submit" class="btn primary small">Create webhook</button>
      </form>
      <div class="list">
        ${(whs || [])
          .map(
            (wh) => `
          <div class="list-item">
            <div class="grow">
              <div class="title">${esc(wh.slug)}</div>
              <div class="sub">→ ${esc(botNameById(wh.target_bot_id))} · ${esc(wh.secret_mode)} · ${wh.enabled ? "enabled" : "disabled"}</div>
              <div class="sub mono">${esc(webhookURL(wh.slug))}</div>
            </div>
            <button class="btn small ghost" data-action="copy-webhook" data-url="${escAttr(webhookURL(wh.slug))}">Copy URL</button>
            <button class="btn small danger" data-action="delete-webhook" data-webhook-id="${escAttr(wh.id)}">Delete</button>
          </div>`
          )
          .join("") || `<div class="muted small">No webhooks yet.</div>`}
      </div>`;
  } catch (e) {
    pane.innerHTML = `<div class="muted small">${esc(e.message)}</div>`;
  }
}

function renderSkillChecks(skills) {
  if (!skills || !skills.length) return `<div class="muted small">No skills installed.</div>`;
  return skills
    .map(
      (s) => `
    <label class="check-row">
      <input type="checkbox" name="skill" value="${escAttr(s.name)}" ${s.enabled ? "checked" : ""}>
      <span class="name">${esc(s.name)}</span>
      <span class="desc">${esc(s.scope)}${s.description ? " · " + esc(s.description) : ""}</span>
    </label>`
    )
    .join("");
}

function renderSkillSources(sources, readOnly = false) {
  if (!sources || !sources.length) return `<div class="muted small">No skill repositories installed.</div>`;
  return sources
    .map(
      (s) => `
    <div class="list-item">
      <div class="grow">
        <div class="title">${esc(s.name)}</div>
        <div class="sub mono">${esc(s.repo_url)}${s.ref ? " @" + esc(s.ref) : ""}</div>
      </div>
      ${readOnly ? "" : `
      <button class="btn small ghost" data-action="update-source" data-source-id="${escAttr(s.id)}">Pull</button>
      <button class="btn small danger" data-action="delete-source" data-source-id="${escAttr(s.id)}">Remove</button>`}
    </div>`
    )
    .join("");
}

async function loadPodSkillsPane(podId, root) {
  const pane = root.querySelector('[data-pane="skills"]');
  try {
    const res = await api(`/api/skills?pod_id=${encodeURIComponent(podId)}`);
    pane.innerHTML = `
      <div class="muted small" style="margin-bottom:10px">Uncheck a skill to disable it for this Pod (adds it to the Pod's disabled_skills).</div>
      <div id="pod-skill-list">${renderSkillChecks(res.skills || [])}</div>
      <form data-form="install-skill" data-scope="pod" data-pod-id="${escAttr(podId)}" style="margin-top:16px; padding-top:14px; border-top:1px solid var(--border)">
        <div class="field-row">
          ${field("Git repo URL", `<input type="text" name="repo_url" placeholder="https://github.com/org/agent-skills">`)}
          ${field("Ref (optional)", `<input type="text" name="ref" placeholder="main">`)}
        </div>
        <button type="submit" class="btn primary small">Install skill repo into Pod</button>
      </form>
      <div class="list" style="margin-top:14px">${renderSkillSources((res.sources || []).filter((s) => s.scope === "pod"))}</div>`;
    $$('input[name="skill"]', pane).forEach((cb) => cb.addEventListener("change", () => togglePodSkill(podId, cb)));
  } catch (e) {
    pane.innerHTML = `<div class="muted small">${esc(e.message)}</div>`;
  }
}

async function togglePodSkill(podId, cb) {
  const pod = state.pods.find((p) => p.id === podId);
  if (!pod) return;
  const name = cb.value;
  const disabled = new Set(pod.disabled_skills || []);
  if (cb.checked) disabled.delete(name);
  else disabled.add(name);
  try {
    await api(`/api/pods/${podId}`, { method: "PUT", body: { disabled_skills: [...disabled] } });
    pod.disabled_skills = [...disabled];
    toast(cb.checked ? `Enabled ${name}` : `Disabled ${name}`, "ok");
  } catch (e) {
    toast(e.message, "error");
    cb.checked = !cb.checked;
  }
}

// --- Bot modal -------------------------------------------------------------

const GOLDENEYE_CONFIG_KEYS = ["preset", "shape", "eyeColor", "texture", "torsoPreset", "torsoStyle", "torsoTexture", "retro"];
const RATCHET_CONFIG_KEYS = ["ratchetTheme", "ratchetColors", "headShape", "torsoShape", "ratchetMorph", "chestStyle", "chestIcon", "chestSvg", "title"];

// <option>s for the colour themes a phosphor head offers, with the bot's
// current theme for that head selected.
function phosphorThemeOptions(head, avatarConfig) {
  const current = phosphorThemeId(avatarConfig || "", head);
  return phosphorThemesFor(head)
    .map((t) => `<option value="${escAttr(t.id)}" ${t.id === current ? "selected" : ""}>${esc(t.label)}</option>`)
    .join("");
}

// Writes the colour theme picked in the bot form into `cfg`, for the heads
// whose only option is a phosphor colour theme.
function applyPhosphorThemeFromForm(cfg, form, head) {
  const key = PHOSPHOR_THEME_KEYS[head];
  const sel = form && form.querySelector("#bot-phosphor-theme");
  if (key && sel) cfg[key] = sel.value;
  return cfg;
}

function parseAvatarConfigObject(raw) {
  if (raw && typeof raw === "string") {
    try {
      const p = JSON.parse(raw);
      if (p && typeof p === "object" && !Array.isArray(p)) return p;
    } catch {
      /* ignore */
    }
    return {};
  }
  if (raw && typeof raw === "object" && !Array.isArray(raw)) return raw;
  return {};
}

// Parses the Ratchet avatar_config, optionally assigning a random theme when
// none is set (used when opening + New Bot so it starts with a fresh theme).
function parseBotRatchetConfig(raw, opts = {}) {
  const cfg = normalizeRatchetConfig(raw);
  const obj = parseAvatarConfigObject(raw);
  const hasTheme = Boolean(obj.ratchetTheme || obj.theme);
  if (opts.randomThemeIfUnset && !hasTheme) {
    cfg.ratchetTheme = pickRandomRatchetTheme();
  }
  return cfg;
}

function buildRatchetConfigFromForm(form) {
  const themeSel = form.querySelector("#bot-rat-theme");
  const headSel = form.querySelector("#bot-rat-head-shape");
  const torsoSel = form.querySelector("#bot-rat-torso-shape");
  const chestSel = form.querySelector("#bot-rat-chest-style");
  const iconSel = form.querySelector("#bot-rat-chest-icon");
  const svgTa = form.querySelector("#bot-rat-chest-svg");
  const colorsWrap = form.querySelector(".rat-swatches");
  const cfg = {
    ratchetTheme: themeSel ? themeSel.value : "classic",
    headShape: headSel ? headSel.value : "standard",
    torsoShape: torsoSel ? torsoSel.value : "standard",
    chestStyle: chestSel ? chestSel.value : "dispatch",
    chestIcon: iconSel ? iconSel.value : "docker",
  };
  const custom = {};
  if (colorsWrap && colorsWrap.dataset.customColors === "1") {
    for (const inp of colorsWrap.querySelectorAll('input[data-rat-color]')) {
      const v = String(inp.value || "").trim();
      if (/^#[0-9a-fA-F]{6}$/.test(v)) custom[inp.dataset.ratColor] = v;
    }
  }
  if (Object.keys(custom).length) cfg.ratchetColors = custom;
  const svgText = svgTa ? svgTa.value.trim() : "";
  if (svgText) cfg.chestSvg = svgText;
  return cfg;
}

// Module-level preview sync used by delegated ratchet actions (Randomize,
// Reset colors, icon pills, SVG upload/clear) so they can live-update the TV
// without reaching into openBotModal's onMount closure.
function syncBotModalAvatarPreview() {
  const form = document.querySelector('#modal-root form[data-form="bot"]');
  if (!form) return;
  const headSel = form.querySelector("#bot-avatar-head-select");
  if (!headSel) return;
  const head = normalizeAvatarHead(headSel.value);
  const gePanel = form.querySelector("#bot-goldeneye-panel");
  const ratPanel = form.querySelector("#bot-ratchet-panel");
  const phosphorPanel = form.querySelector("#bot-phosphor-panel");
  if (gePanel) gePanel.hidden = head !== "goldeneye";
  if (ratPanel) ratPanel.hidden = head !== "ratchet";
  if (phosphorPanel) phosphorPanel.hidden = !PHOSPHOR_THEME_KEYS[head];
  state.previewAvatarHead = head;
  const botId = form.dataset.botId || "";
  const existing = botId ? findBot(botId) : null;
  const baseCfg = parseAvatarConfigObject(existing ? existing.avatar_config : "");
  if (head === "goldeneye") {
    for (const k of GOLDENEYE_CONFIG_KEYS) delete baseCfg[k];
    Object.assign(baseCfg, buildGoldeneyeConfigFromForm(form, form.dataset.podId || ""));
    state.previewAvatarConfig = JSON.stringify(baseCfg);
  } else if (head === "ratchet") {
    for (const k of RATCHET_CONFIG_KEYS) delete baseCfg[k];
    Object.assign(baseCfg, buildRatchetConfigFromForm(form));
    state.previewAvatarConfig = JSON.stringify(baseCfg);
  } else if (PHOSPHOR_THEME_KEYS[head]) {
    state.previewAvatarConfig = JSON.stringify(applyPhosphorThemeFromForm(baseCfg, form, head));
  } else {
    state.previewAvatarConfig = "";
  }
  syncAvatarTVMeta();
}

function parseBotGoldeneyeConfig(raw) {
  let obj = {};
  if (raw && typeof raw === "string") {
    try {
      const parsed = JSON.parse(raw);
      if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) obj = parsed;
    } catch {
      /* ignore */
    }
  } else if (raw && typeof raw === "object" && !Array.isArray(raw)) {
    obj = raw;
  }
  const presetId = obj.preset && GOLDENEYE_PRESETS[obj.preset] ? obj.preset : "agent";
  const preset = GOLDENEYE_PRESETS[presetId] || GOLDENEYE_PRESETS.agent;
  const shape = GOLDENEYE_SHAPES.includes(obj.shape) ? obj.shape : preset.shape || "oval";
  const eyeColor = /^#[0-9a-fA-F]{6}$/.test(String(obj.eyeColor || "")) ? obj.eyeColor : preset.eyeColor || "#617d89";
  const texture = typeof obj.texture === "string" ? obj.texture.trim() : "";
  const torsoPreset = GOLDENEYE_TORSO_PRESETS[obj.torsoPreset] ? obj.torsoPreset : "auto";
  const torsoStyle = GOLDENEYE_TORSO_STYLES.includes(obj.torsoStyle) ? obj.torsoStyle : "auto";
  const torsoTexture = typeof obj.torsoTexture === "string" ? obj.torsoTexture.trim() : "";
  const retro = obj.retro && typeof obj.retro === "object" ? obj.retro : {};
  return { preset: presetId, shape, eyeColor, texture, torsoPreset, torsoStyle, torsoTexture, retro };
}

function resolveGoldeneyeTextureInput(rawVal, podId) {
  const v = String(rawVal || "").trim();
  if (!v) return "";
  if (v.startsWith("/workspace/") && podId) {
    return `/api/pods/${encodeURIComponent(podId)}/files?path=${encodeURIComponent(v)}`;
  }
  return v;
}

function buildGoldeneyeConfigFromForm(form, podId) {
  const presetSel = form.querySelector("#bot-ge-preset");
  const shapeSel = form.querySelector("#bot-ge-shape");
  const eyeInp = form.querySelector("#bot-ge-eye-color");
  const texInp = form.querySelector("#bot-ge-texture");
  const torsoPresetSel = form.querySelector("#bot-ge-torso-preset");
  const torsoStyleSel = form.querySelector("#bot-ge-torso-style");
  const torsoTexInp = form.querySelector("#bot-ge-torso-texture");
  const nearestCb = form.querySelector('[name="ge_nearest"]');
  const snapCb = form.querySelector('[name="ge_snap_dither"]');
  const preset = presetSel && GOLDENEYE_PRESETS[presetSel.value] ? presetSel.value : "agent";
  const shape = shapeSel && GOLDENEYE_SHAPES.includes(shapeSel.value) ? shapeSel.value : "oval";
  const eyeColor = eyeInp && /^#[0-9a-fA-F]{6}$/.test(eyeInp.value) ? eyeInp.value : "#617d89";
  const texture = resolveGoldeneyeTextureInput(texInp ? texInp.value : "", podId);
  const cfg = { preset, shape, eyeColor };
  if (texture) cfg.texture = texture;
  const torsoPreset = torsoPresetSel && GOLDENEYE_TORSO_PRESETS[torsoPresetSel.value] ? torsoPresetSel.value : "auto";
  const torsoStyle = torsoStyleSel && GOLDENEYE_TORSO_STYLES.includes(torsoStyleSel.value) ? torsoStyleSel.value : "auto";
  const torsoTexture = resolveGoldeneyeTextureInput(torsoTexInp ? torsoTexInp.value : "", podId);
  if (torsoPreset !== "auto") cfg.torsoPreset = torsoPreset;
  if (torsoStyle !== "auto") cfg.torsoStyle = torsoStyle;
  if (torsoTexture) cfg.torsoTexture = torsoTexture;
  const nearest = Boolean(nearestCb && nearestCb.checked);
  const snap = Boolean(snapCb && snapCb.checked);
  if (nearest || snap) {
    cfg.retro = {
      nearest,
      texResolution: nearest ? 128 : 1024,
      vertexSnap: snap,
      quantizeDither: snap,
    };
  }
  return cfg;
}

// True when the picker is still sitting on one of the built-in preset eye
// colors (i.e. the user has not chosen a custom override yet). The AI texture
// pipeline may then adopt the eye color it actually painted.
function goldeneyeEyeColorIsPresetDefault(value) {
  const v = String(value || "").trim().toLowerCase();
  if (!v) return false;
  return Object.values(GOLDENEYE_PRESETS).some(
    (p) => String((p && p.eyeColor) || "").trim().toLowerCase() === v
  );
}

function goldeneyeDetectedEyeColor(res) {
  const v = String((res && res.detected_eye_color) || "").trim();
  return /^#[0-9a-fA-F]{6}$/.test(v) ? v : "";
}

async function generateBotGoldeneyeTexture(botId) {
  const bot = findBot(botId);
  if (!bot) return;
  const form = $('#modal-root form[data-form="bot"]');
  const promptInp = $("#bot-ge-gen-prompt");
  const btn = $("#bot-ge-gen-btn");
  const statusEl = $("#bot-ge-gen-status");
  const prompt = String((promptInp && promptInp.value) || "").trim();
  if (!prompt) {
    toast("Describe the character appearance first (e.g. 'grizzled cyberpunk detective with silver beard')", "error");
    if (promptInp) promptInp.focus();
    return;
  }
  const shape = (form && form.querySelector("#bot-ge-shape")?.value) || "oval";
  const eyeColor = (form && form.querySelector("#bot-ge-eye-color")?.value) || "#617d89";
  let templateDataURL = "";
  try {
    const cv = paintGoldeneyeTemplate(1024);
    if (cv && typeof cv.toDataURL === "function") {
      templateDataURL = cv.toDataURL("image/png");
    }
  } catch {
    /* optional reference template */
  }
  if (btn) {
    btn.disabled = true;
    btn.textContent = "✨ Generating UV Atlas…";
  }
  if (statusEl) {
    statusEl.hidden = false;
    statusEl.textContent = "Painting 1024×1024 GOLDENEYE_UV_V1 character texture via account image pipeline…";
  }
  try {
    const res = await api(`/api/bots/${encodeURIComponent(botId)}/avatar/generate-texture`, {
      method: "POST",
      body: {
        prompt,
        shape,
        eye_color: eyeColor,
        template_data_url: templateDataURL,
      },
    });
    const texInp = $("#bot-ge-texture");
    if (texInp && res && res.texture_url) {
      texInp.value = res.texture_url;
    }
    // Adopt the painted eye color only when the picker is still on a preset
    // default; an explicit custom override is always preserved.
    const eyeInp = form ? form.querySelector("#bot-ge-eye-color") : null;
    const detectedEye = goldeneyeDetectedEyeColor(res);
    if (eyeInp && detectedEye && goldeneyeEyeColorIsPresetDefault(eyeInp.value)) {
      eyeInp.value = detectedEye;
      eyeInp.dispatchEvent(new Event("change"));
    }
    if (form) {
      state.previewAvatarHead = "goldeneye";
      state.previewAvatarConfig = JSON.stringify(buildGoldeneyeConfigFromForm(form, bot.pod_id));
      syncAvatarTVMeta();
    }
    await refreshPods();
    if (statusEl) {
      statusEl.textContent = `Saved to ${(res && res.path) || "/workspace"} and applied to 3D head!`;
    }
    toast("Goldeneye 3D character texture generated & applied!", "ok");
  } catch (e) {
    if (statusEl) statusEl.textContent = e.message || String(e);
    toast(e.message || String(e), "error");
  } finally {
    if (btn) {
      btn.disabled = false;
      btn.textContent = "✨ Generate Texture";
    }
  }
}

async function generateBotGoldeneyeTorsoTexture(botId) {
  const bot = findBot(botId);
  if (!bot) return;
  const form = $('#modal-root form[data-form="bot"]');
  const promptInp = $("#bot-ge-torso-gen-prompt");
  const btn = $("#bot-ge-torso-gen-btn");
  const statusEl = $("#bot-ge-torso-gen-status");
  const prompt = String((promptInp && promptInp.value) || "").trim();
  if (!prompt) {
    toast("Describe the outfit/torso first (e.g. 'black leather Deus Ex trenchcoat over dark ribbed turtleneck')", "error");
    if (promptInp) promptInp.focus();
    return;
  }
  const torsoStyle = (form && form.querySelector("#bot-ge-torso-style")?.value) || "auto";
  let templateDataURL = "";
  try {
    const cv = paintGoldeneyeTorsoTemplate(1024);
    if (cv && typeof cv.toDataURL === "function") {
      templateDataURL = cv.toDataURL("image/png");
    }
  } catch {
    /* optional reference template */
  }
  if (btn) {
    btn.disabled = true;
    btn.textContent = "✨ Generating Torso UV…";
  }
  if (statusEl) {
    statusEl.hidden = false;
    statusEl.textContent = "Painting 1024×1024 GOLDENEYE_TORSO_UV_V1 outfit texture via account image pipeline…";
  }
  try {
    const res = await api(`/api/bots/${encodeURIComponent(botId)}/avatar/generate-torso-texture`, {
      method: "POST",
      body: {
        prompt,
        torso_style: torsoStyle,
        template_data_url: templateDataURL,
      },
    });
    const texInp = $("#bot-ge-torso-texture");
    if (texInp && res && res.texture_url) {
      texInp.value = res.texture_url;
      texInp.dispatchEvent(new Event("change"));
    }
    if (form) {
      state.previewAvatarHead = "goldeneye";
      state.previewAvatarConfig = JSON.stringify(buildGoldeneyeConfigFromForm(form, bot.pod_id));
      syncAvatarTVMeta();
    }
    await refreshPods();
    if (statusEl) {
      statusEl.textContent = `Saved to ${(res && res.path) || "/workspace"} and applied to 3D torso!`;
    }
    toast("Goldeneye 3D torso texture generated & applied!", "ok");
  } catch (e) {
    if (statusEl) statusEl.textContent = e.message || String(e);
    toast(e.message || String(e), "error");
  } finally {
    if (btn) {
      btn.disabled = false;
      btn.textContent = "✨ Generate Torso Texture";
    }
  }
}

async function alignBotGoldeneyeTexture(botId) {
  const bot = findBot(botId);
  if (!bot) return;
  const form = $('#modal-root form[data-form="bot"]');
  const texInp = $("#bot-ge-texture");
  const btn = $("#bot-ge-align-btn");
  const statusEl = $("#bot-ge-gen-status");
  const rawPath = String((texInp && texInp.value) || "").trim();
  if (!rawPath) {
    toast("Enter or generate a custom /workspace texture first", "error");
    if (texInp) texInp.focus();
    return;
  }
  if (btn) {
    btn.disabled = true;
    btn.textContent = "🎯 Aligning…";
  }
  if (statusEl) {
    statusEl.hidden = false;
    statusEl.textContent = "Detecting facial landmarks & warping texture to GOLDENEYE_UV_V1…";
  }
  try {
    const res = await api(`/api/bots/${encodeURIComponent(botId)}/avatar/align-texture`, {
      method: "POST",
      body: { path: rawPath },
    });
    if (texInp && res && res.texture_url) {
      texInp.value = res.texture_url;
      texInp.dispatchEvent(new Event("change"));
    }
    // Detected eye color only replaces a still-default preset color; custom
    // user overrides survive alignment.
    const eyeInp = form ? form.querySelector("#bot-ge-eye-color") : null;
    const detectedEye = goldeneyeDetectedEyeColor(res);
    if (eyeInp && detectedEye && goldeneyeEyeColorIsPresetDefault(eyeInp.value)) {
      eyeInp.value = detectedEye;
      eyeInp.dispatchEvent(new Event("change"));
    }
    if (form) {
      state.previewAvatarHead = "goldeneye";
      state.previewAvatarConfig = JSON.stringify(buildGoldeneyeConfigFromForm(form, bot.pod_id));
      syncAvatarTVMeta();
    }
    await refreshPods();
    if (statusEl) statusEl.textContent = "Aligned texture to GOLDENEYE_UV_V1 and applied to 3D head!";
    toast("Goldeneye UV texture aligned to 3D mesh!", "ok");
  } catch (e) {
    if (statusEl) statusEl.textContent = e.message || String(e);
    toast(e.message || String(e), "error");
  } finally {
    if (btn) {
      btn.disabled = false;
      btn.textContent = "🎯 Auto-Align";
    }
  }
}

function openBotModal(existing, podId, opts = {}) {
  const b = existing || {};
  const isNew = !existing;
  const avatarHead = normalizeAvatarHead(b.avatar_head);
  const ge = parseBotGoldeneyeConfig(b.avatar_config);
  const geNearest = Boolean(ge.retro && ge.retro.nearest);
  const geSnap = Boolean(ge.retro && (ge.retro.vertexSnap || ge.retro.quantizeDither));
  const imgGenOn = Boolean(state.me && state.me.image_gen_enabled);
  const presetOpts = Object.values(GOLDENEYE_PRESETS)
    .map((p) => `<option value="${escAttr(p.id)}" ${p.id === ge.preset ? "selected" : ""}>${esc(p.label)}</option>`)
    .join("");
  const shapeOpts = GOLDENEYE_SHAPES.map(
    (s) => `<option value="${escAttr(s)}" ${s === ge.shape ? "selected" : ""}>${esc(s)}</option>`
  ).join("");
  const torsoPresetOpts = [`<option value="auto" ${ge.torsoPreset === "auto" || !ge.torsoPreset ? "selected" : ""}>Auto (match character)</option>`]
    .concat(
      Object.values(GOLDENEYE_TORSO_PRESETS)
        .filter((p) => p.id !== "template")
        .map((p) => `<option value="${escAttr(p.id)}" ${p.id === ge.torsoPreset ? "selected" : ""}>${esc(p.label)}</option>`)
    )
    .join("");
  const TORSO_STYLE_LABELS = [
    ["trenchcoat", "Popped Trenchcoat Collar"],
    ["suit", "Tailored Suit Lapels"],
    ["armor", "Ballistic Gorget Armor"],
    ["coat", "Upturned Coat Collar"],
  ];
  const torsoStyleOpts = [`<option value="auto" ${ge.torsoStyle === "auto" || !ge.torsoStyle ? "selected" : ""}>Auto (from outfit)</option>`]
    .concat(TORSO_STYLE_LABELS.map(([id, label]) => `<option value="${escAttr(id)}" ${id === ge.torsoStyle ? "selected" : ""}>${esc(label)}</option>`))
    .join("");
  const geAlignBtn = !isNew
    ? `<button type="button" class="btn small ghost" id="bot-ge-align-btn" data-action="align-bot-ge-texture" data-bot-id="${escAttr(b.id)}" title="Detect facial landmarks, remove any collar/border, and warp this texture to GOLDENEYE_UV_V1">🎯 Auto-Align</button>`
    : "";
  const goldeneyePanel = `
    <div id="bot-goldeneye-panel" class="vault-pod-box" style="margin:6px 0 12px" ${avatarHead === "goldeneye" ? "" : "hidden"}>
      <div style="display:flex; align-items:center; justify-content:space-between; gap:8px; margin-bottom:8px; flex-wrap:wrap">
        <strong style="font-size:12.5px">🎭 Goldeneye 3D Low-Poly Character</strong>
        <a class="btn ghost small" href="/goldeneye.html" target="_blank" rel="noopener">Open 3D UV Studio &amp; Reference Exporter ↗</a>
      </div>
      <div class="field-row triple">
        ${field("Base character preset", `<select name="ge_preset" id="bot-ge-preset">${presetOpts}</select>`)}
        ${field("Head shape", `<select name="ge_shape" id="bot-ge-shape">${shapeOpts}</select>`)}
        ${field("Eye color", `<input type="color" name="ge_eye_color" id="bot-ge-eye-color" value="${escAttr(ge.eyeColor)}" style="height:34px; padding:2px 4px">`)}
      </div>
      ${field(
        "Custom 1024×1024 UV texture (optional)",
        `<div style="display:flex; gap:6px; align-items:center"><input type="text" name="ge_texture" id="bot-ge-texture" value="${escAttr(ge.texture)}" placeholder="/workspace/bots/${escAttr(b.name || "coder")}/goldeneye-texture.png (blank = built-in preset)" style="flex:1">${geAlignBtn}<button type="button" class="btn small ghost" data-action="clear-ge-texture">Clear</button></div>`,
        "Accepts any /workspace/… PNG/WebP UV atlas or /api/pods/… file URL"
      )}
      <div style="border-top:1px solid var(--border); padding-top:10px; margin-top:8px">
        <strong style="font-size:12px">🧥 Upper Torso &amp; Collar (<code>GOLDENEYE_TORSO_UV_V1</code>)</strong>
        <div class="field-row" style="margin-top:6px">
          ${field("Torso outfit preset", `<select name="ge_torso_preset" id="bot-ge-torso-preset">${torsoPresetOpts}</select>`)}
          ${field("Collar silhouette", `<select name="ge_torso_style" id="bot-ge-torso-style">${torsoStyleOpts}</select>`)}
        </div>
        ${field(
          "Custom 1024×1024 torso UV texture (optional)",
          `<div style="display:flex; gap:6px; align-items:center"><input type="text" name="ge_torso_texture" id="bot-ge-torso-texture" value="${escAttr(ge.torsoTexture)}" placeholder="/workspace/bots/${escAttr(b.name || "coder")}/goldeneye-torso-texture.png (blank = built-in outfit)" style="flex:1"><button type="button" class="btn small ghost" data-action="clear-ge-torso-texture">Clear</button></div>`
        )}
      </div>
      <div style="display:flex; gap:14px; flex-wrap:wrap; margin:4px 0 10px">
        <label class="check-row" style="margin:0"><input type="checkbox" name="ge_nearest" ${geNearest ? "checked" : ""}> <span class="name">Retro 128px nearest-neighbor</span></label>
        <label class="check-row" style="margin:0"><input type="checkbox" name="ge_snap_dither" ${geSnap ? "checked" : ""}> <span class="name">N64 vertex snap &amp; Bayer dither</span></label>
      </div>
      ${
        !isNew
          ? `<div style="border-top:1px solid var(--border); padding-top:10px; margin-top:6px">
               <div class="small muted" style="margin-bottom:6px">
                 <strong>✨ AI Character Texture Pipeline:</strong> Repaints the mesh's <code>GOLDENEYE_UV_V1</code> unfolded face-pelt template using your account's OpenAI-compatible image key, then automatically detects facial landmarks and landmark-aligns the generated texture to <code>GOLDENEYE_UV_V1</code>${!imgGenOn ? ` — <button type="button" class="btn small ghost" data-action="open-image-settings">🎨 Configure Account Key</button>` : ""}.
               </div>
               <div style="display:flex; gap:6px; align-items:center">
                 <input type="text" id="bot-ge-gen-prompt" placeholder="Describe character (e.g. cyberpunk detective with silver beard and neon temple scar)" style="flex:1">
                 <button type="button" class="btn small primary" id="bot-ge-gen-btn" data-action="generate-bot-ge-texture" data-bot-id="${escAttr(b.id)}">✨ Generate Texture</button>
               </div>
               <div id="bot-ge-gen-status" class="small muted" style="margin-top:5px" hidden></div>
               <div style="display:flex; gap:6px; align-items:center; margin-top:8px">
                 <input type="text" id="bot-ge-torso-gen-prompt" placeholder="Describe outfit / torso (e.g. black leather Deus Ex trenchcoat over dark ribbed turtleneck)" style="flex:1">
                 <button type="button" class="btn small primary" id="bot-ge-torso-gen-btn" data-action="generate-bot-ge-torso-texture" data-bot-id="${escAttr(b.id)}">✨ Generate Torso Texture</button>
               </div>
               <div id="bot-ge-torso-gen-status" class="small muted" style="margin-top:5px" hidden></div>
             </div>`
          : `<div class="small muted">Save this bot first to generate a custom AI UV texture directly into <code>/workspace/bots/…</code>, or ask the bot to call <code>generate_image(goldeneye_uv_texture=true, apply_to_my_avatar=true)</code>.</div>`
      }
    </div>`;

  const ratchet = parseBotRatchetConfig(b.avatar_config, { randomThemeIfUnset: isNew });
  const ratchetPalette = resolveRatchetPalette(ratchet);
  const ratchetThemeOpts = RATCHET_THEMES.map(
    (t) => `<option value="${escAttr(t.id)}" ${t.id === ratchet.ratchetTheme ? "selected" : ""}>${esc(t.label)}</option>`
  ).join("");
  const ratchetHeadOpts = RATCHET_HEAD_SHAPES.map(
    (s) => `<option value="${escAttr(s.id)}" ${s.id === ratchet.headShape ? "selected" : ""}>${esc(s.label)}</option>`
  ).join("");
  const ratchetTorsoOpts = RATCHET_TORSO_SHAPES.map(
    (s) => `<option value="${escAttr(s.id)}" ${s.id === ratchet.torsoShape ? "selected" : ""}>${esc(s.label)}</option>`
  ).join("");
  const ratchetChestOpts = RATCHET_CHEST_STYLES.map(
    (s) => `<option value="${escAttr(s.id)}" ${s.id === ratchet.chestStyle ? "selected" : ""}>${esc(s.label)}</option>`
  ).join("");
  const ratchetIconOpts = RATCHET_CHEST_ICONS.map(
    (ic) => `<option value="${escAttr(ic.id)}" ${ic.id === ratchet.chestIcon ? "selected" : ""}>${esc(ic.label)}</option>`
  ).join("");
  const ratchetIconPills = RATCHET_CHEST_ICONS.map(
    (ic) => `<button type="button" class="rat-icon-pill ${ic.id === ratchet.chestIcon ? "active" : ""}" data-action="pick-ratchet-icon" data-icon-id="${escAttr(ic.id)}" title="${escAttr(ic.label)}">${esc(ic.label)}</button>`
  ).join("");
  const ratchetPanel = `
    <div id="bot-ratchet-panel" class="vault-pod-box" style="margin:6px 0 12px" ${avatarHead === "ratchet" ? "" : "hidden"}>
      <div style="display:flex; align-items:center; justify-content:space-between; gap:8px; margin-bottom:8px; flex-wrap:wrap">
        <strong style="font-size:12.5px">🤖 Ratchet Vector-CRT Customization</strong>
        <button type="button" class="btn ghost small" data-action="randomize-ratchet-avatar">🎲 Randomize Look</button>
      </div>
      <div class="field-row triple">
        ${field("Color theme", `<select name="rat_theme" id="bot-rat-theme">${ratchetThemeOpts}</select>`)}
        ${field("Head morph", `<select name="rat_head_shape" id="bot-rat-head-shape">${ratchetHeadOpts}</select>`)}
        ${field("Torso frame", `<select name="rat_torso_shape" id="bot-rat-torso-shape">${ratchetTorsoOpts}</select>`)}
      </div>
      <div class="rat-color-row">
        <span class="small muted">Custom colors</span>
        <div class="rat-swatches" data-custom-colors="${ratchet.ratchetColors && Object.keys(ratchet.ratchetColors).length ? "1" : "0"}">
          <label class="rat-swatch"><span>Primary</span><input type="color" data-rat-color="primary" value="${escAttr(ratchetPalette.primaryHex)}"></label>
          <label class="rat-swatch"><span>Secondary</span><input type="color" data-rat-color="secondary" value="${escAttr(ratchetPalette.secondaryHex)}"></label>
          <label class="rat-swatch"><span>Accent</span><input type="color" data-rat-color="accent" value="${escAttr(ratchetPalette.accentHex)}"></label>
          <label class="rat-swatch"><span>Eyes</span><input type="color" data-rat-color="highlight" value="${escAttr(ratchetPalette.highlightHex)}"></label>
          <button type="button" class="btn ghost small" data-action="reset-ratchet-colors">Reset to theme</button>
        </div>
      </div>
      ${field("Chest plate style", `<select name="rat_chest_style" id="bot-rat-chest-style">${ratchetChestOpts}</select>`)}
      <div id="bot-rat-icon-box" ${ratchet.chestStyle === "icon" ? "" : "hidden"}>
        ${field("Chest icon", `<select name="rat_chest_icon" id="bot-rat-chest-icon">${ratchetIconOpts}</select>`)}
        <div class="rat-icon-grid">${ratchetIconPills}</div>
      </div>
      <div id="bot-rat-svg-box" ${ratchet.chestStyle === "svg" ? "" : "hidden"}>
        <div style="display:flex; gap:6px; align-items:center; margin-bottom:6px; flex-wrap:wrap">
          <button type="button" class="btn small" data-action="upload-ratchet-svg">⬆ Upload .svg</button>
          <input type="file" id="bot-rat-svg-file" accept=".svg,image/svg+xml" hidden>
          <button type="button" class="btn ghost small" data-action="clear-ratchet-svg">Clear</button>
          <span id="bot-rat-svg-status" class="small muted"></span>
        </div>
        <textarea id="bot-rat-chest-svg" rows="4" class="mono" spellcheck="false" placeholder="<svg viewBox=&quot;0 0 24 24&quot;><path d=&quot;...&quot;/></svg>">${esc(ratchet.chestSvg)}</textarea>
      </div>
    </div>`;

  const phosphorPanel = `
    <div id="bot-phosphor-panel" class="vault-pod-box" style="margin:6px 0 12px" ${PHOSPHOR_THEME_KEYS[avatarHead] ? "" : "hidden"}>
      ${field("Color theme", `<select name="phosphor_theme" id="bot-phosphor-theme">${phosphorThemeOptions(avatarHead, b.avatar_config)}</select>`)}
    </div>`;

  const pod = state.pods.find((p) => p.id === podId) || null;
  const podLocked = Boolean(pod && isPodLocked(pod));
  const botSt = !isNew ? botStateOf(b).state || "sleeping" : "sleeping";
  const botActive = !isNew ? isBotActive(b) : false;
  const botTabs = [
    ["general", "General"],
    ["avatar", "Avatar"],
    ["model", "Model"],
    ["runtime", "Runtime"],
    ["skills", "Skills"],
  ];

  const body = `
    ${tabBar("bot-tab", botTabs, "general")}
    <form data-form="bot" data-bot-id="${escAttr(b.id || "")}" data-pod-id="${escAttr(podId || "")}">
      <div data-pane="general">
        <div class="field-row">
          ${field("Name (slug)", `<input type="text" name="name" id="bot-name-input" value="${escAttr(b.name || "")}" placeholder="coder">`, esc("Lowercase a-z, 0-9, - and _ (used for /workspace/bots/<name> & send_bot_message)"))}
          ${field("Display name", `<input type="text" name="display_name" id="bot-display-name-input" value="${escAttr(b.display_name || "")}" placeholder="Coder">`)}
        </div>
        ${field("Description (Pod Roster)", `<input type="text" name="description" value="${escAttr(b.description || "")}" placeholder="Writes and edits code in /workspace/projects">`)}
        <div class="field">
          <details class="builtin-prompt">
            <summary>Built-in Ratchet system prompt</summary>
            <div class="builtin-prompt-body">
              <textarea id="bot-builtin-system-prompt" class="builtin-system-prompt" rows="12" readonly spellcheck="false">Loading built-in system prompt…</textarea>
              <div class="hint">Always included first (covers sandbox rules, secret tools, mandatory secret-exposure alerts, Pod roster, skills index, and MEMORY.md).</div>
            </div>
          </details>
        </div>
        ${field("Custom system prompt (appended below built-in prompt)", `<textarea name="system_prompt" rows="5" placeholder="Optional bot-specific role, persona, workflows, or project conventions…">${esc(b.system_prompt || "")}</textarea>`, "Concatenated onto the built-in Ratchet system prompt above.")}
      </div>
      <div data-pane="avatar" hidden>
        <div class="field-row">
          ${field("Voice (Phonon TTS)", `<div style="display:flex; gap:6px; align-items:center"><select name="tts_voice" id="bot-tts-voice-select" style="flex:1">${renderVoiceOptions(b.tts_voice)}</select><button type="button" class="btn small" id="bot-tts-preview-btn" data-action="preview-bot-voice" ${!ttsServerEnabled() ? `disabled title="Phonon TTS is not configured on the server"` : `title="Hear a sample in this voice"`}>▶ Preview</button></div>`)}
          ${field("Avatar (TV shader)", `<select name="avatar_head" id="bot-avatar-head-select">${AVATAR_HEADS.filter((h) => h.id !== "shader" || h.id === avatarHead || (state.me && state.me.avatar_shaders_enabled)).map((h) => `<option value="${escAttr(h.id)}" ${h.id === avatarHead ? "selected" : ""}>${esc(h.label)}</option>`).join("")}</select>`, "Shader head shown on the TV set and beside this bot in the sidebar")}
        </div>
        <div class="field">
          <label>Voice style</label>
          <select name="tts_style" id="bot-tts-style-select">${renderVoiceStyleOptions(b.tts_style)}</select>
          <div class="hint" id="bot-tts-style-hint"></div>
          <textarea name="tts_style_prompt" id="bot-tts-style-prompt" rows="3" style="margin-top:6px" spellcheck="true"></textarea>
        </div>
        ${goldeneyePanel}
        ${ratchetPanel}
        ${phosphorPanel}
      </div>
      <div data-pane="model" hidden>
        <div class="field-row">
          ${field("Model", `<input type="text" name="model" value="${escAttr(b.model || "")}" placeholder="${escAttr((state.me && state.me.default_model) || "Qwen4-35B-A3B")}">`)}
          ${field(
            "Reasoning effort",
            `<select name="reasoning_effort">
              <option value="" ${!b.reasoning_effort ? "selected" : ""}>default (provider)</option>
              <option value="low" ${b.reasoning_effort === "low" ? "selected" : ""}>low</option>
              <option value="medium" ${b.reasoning_effort === "medium" ? "selected" : ""}>medium</option>
              <option value="high" ${b.reasoning_effort === "high" ? "selected" : ""}>high</option>
            </select>`
          )}
        </div>
        ${field("Vision model (optional)", `<input type="text" name="vision_model" value="${escAttr(b.vision_model || "")}" placeholder="${escAttr((state.me && state.me.vision_model) || "same as Model (requires mmproj)")}">`, "Used automatically when a message includes drawings or images")}
        <div class="field-row">
          ${field("Temperature", `<input type="number" name="temperature" step="0.1" value="${num(b.temperature, 0.7)}">`)}
          ${field("Context window", `<input type="number" name="context_window" value="${num(b.context_window, 32768)}">`)}
        </div>
      </div>
      <div data-pane="runtime" hidden>
        ${field("Default cwd", `<input type="text" name="default_cwd" value="${escAttr(b.default_cwd || "")}" placeholder="/workspace/projects">`)}
        ${
          podLocked
            ? field(
                "Environment variables",
                `<div class="vault-pod-box small muted" data-locked-env="1">${POD_LOCKED_EMOJI} Encrypted at rest — unlock this Pod to view or edit environment variables.</div>`
              )
            : field(
                "Environment variables",
                `<textarea name="env" rows="3" placeholder="KEY=VALUE">${esc(objToKV(b.env || {}))}</textarea>`,
                pod && pod.encrypted
                  ? "One KEY=VALUE per line · Encrypted at rest with this Pod's zero-knowledge key"
                  : "One KEY=VALUE per line"
              )
        }
      </div>
      <div data-pane="skills" hidden>
        <div data-skill-section>
          <div class="muted small" style="margin:4px 0 10px">Disabled skills (uncheck to disable a global/pod skill for this bot):</div>
          <div id="bot-skill-list"><div class="muted small">Loading skills…</div></div>
        </div>
      </div>
      <div style="display:flex; gap:8px; align-items:center; justify-content:space-between; flex-wrap:wrap; margin-top:14px">
        <div style="display:flex; gap:8px; flex-wrap:wrap">
          ${opts.fromPodBots && podId ? `<button type="button" class="btn ghost" data-action="back-to-pod-bots" data-pod-id="${escAttr(podId)}">← Pod Bots</button>` : ""}
          ${
            !isNew
              ? `<button type="button" class="btn ghost" id="bot-modal-compact-btn" data-action="compact" data-bot-id="${escAttr(b.id)}" ${podLocked || botActive ? "disabled" : ""}>${botSt === "compacting" ? "Compacting…" : "Compact"}</button>`
              : ""
          }
        </div>
        <div style="display:flex; gap:8px; margin-left:auto">
          ${
            !isNew
              ? b.archived
                ? `<button type="button" class="btn ghost" data-action="unarchive-bot-from-modal" data-bot-id="${escAttr(b.id)}" data-from-pod-bots="${opts.fromPodBots ? "1" : "0"}">Restore Bot</button>`
                : `<button type="button" class="btn ghost bot-archive-btn" data-action="archive-bot-from-modal" data-bot-id="${escAttr(b.id)}" data-from-pod-bots="${opts.fromPodBots ? "1" : "0"}">Archive Bot</button>`
              : ""
          }
          ${isNew ? `<button type="submit" class="btn primary">Create Bot</button>` : `<span class="hint" id="bot-autosave-status" role="status" aria-live="polite" style="align-self:center">Changes save automatically</span>`}
        </div>
      </div>
    </form>`;

  openModal(isNew ? "New Bot" : `Bot · ${esc(b.display_name || b.name)}`, body, {
    onMount: async (root) => {
      const builtinEl = root.querySelector("#bot-builtin-system-prompt");
      if (builtinEl && podId) {
        const qs = b.id ? `?bot_id=${encodeURIComponent(b.id)}` : "";
        api(`/api/pods/${encodeURIComponent(podId)}/builtin-system-prompt${qs}`)
          .then((res) => {
            if (builtinEl.isConnected && res && typeof res.builtin_prompt === "string") {
              builtinEl.value = res.builtin_prompt;
            }
          })
          .catch((err) => {
            if (builtinEl.isConnected) {
              builtinEl.value = `(Could not load built-in system prompt: ${err.message || err})`;
            }
          });
      }
      const form = root.querySelector("form");
      if (form) {
        form.addEventListener(
          "invalid",
          (ev) => {
            const pane = ev.target.closest("[data-pane]");
            if (pane && pane.hidden) {
              const tabBtn = root.querySelector(`.tab[data-tab="${pane.dataset.pane}"]`);
              if (tabBtn) switchTab(tabBtn);
            }
          },
          true
        );
      }
      const nameInp = root.querySelector("#bot-name-input");
      const displayInp = root.querySelector("#bot-display-name-input");
      if (isNew) {
        if (displayInp) {
          displayInp.addEventListener("input", () => {
            if (nameInp) nameInp.placeholder = slugifyPodInput(displayInp.value) || "coder";
          });
        }
      } else if (nameInp && displayInp) {
        const displayTrackedSlug = (b.display_name || "") === (b.name || "") || slugifyPodInput(b.display_name || "") === (b.name || "");
        let displayTouched = false;
        displayInp.addEventListener("input", () => {
          displayTouched = true;
        });
        nameInp.addEventListener("input", () => {
          if (!displayTouched && displayTrackedSlug) {
            displayInp.value = nameInp.value;
          }
        });
      }
      // Live-preview the chosen shader head (Goldeneye + Ratchet customization
      // options) on the top-left TV set as soon as the user adjusts any picker.
      const avatarSel = root.querySelector("#bot-avatar-head-select");
      const gePanel = root.querySelector("#bot-goldeneye-panel");
      const ratPanel = root.querySelector("#bot-ratchet-panel");
      const phosphorPanel = root.querySelector("#bot-phosphor-panel");
      const phosphorSel = root.querySelector("#bot-phosphor-theme");
      const syncModalAvatarPreview = () => {
        if (!avatarSel) return;
        const head = normalizeAvatarHead(avatarSel.value);
        if (gePanel) gePanel.hidden = head !== "goldeneye";
        if (ratPanel) ratPanel.hidden = head !== "ratchet";
        if (phosphorPanel) phosphorPanel.hidden = !PHOSPHOR_THEME_KEYS[head];
        state.previewAvatarHead = head;
        const baseCfg = parseAvatarConfigObject(existing ? existing.avatar_config : "");
        if (head === "goldeneye" && form) {
          for (const k of GOLDENEYE_CONFIG_KEYS) delete baseCfg[k];
          Object.assign(baseCfg, buildGoldeneyeConfigFromForm(form, podId));
          state.previewAvatarConfig = JSON.stringify(baseCfg);
        } else if (head === "ratchet" && form) {
          for (const k of RATCHET_CONFIG_KEYS) delete baseCfg[k];
          Object.assign(baseCfg, buildRatchetConfigFromForm(form));
          state.previewAvatarConfig = JSON.stringify(baseCfg);
        } else if (PHOSPHOR_THEME_KEYS[head] && form) {
          state.previewAvatarConfig = JSON.stringify(applyPhosphorThemeFromForm(baseCfg, form, head));
        } else {
          state.previewAvatarConfig = "";
        }
        syncAvatarTVMeta();
      };
      if (avatarSel) {
        // Each phosphor head has its own themes and a bot keeps a separate
        // choice for each, so the picker follows the head that is selected.
        avatarSel.addEventListener("change", () => {
          const head = normalizeAvatarHead(avatarSel.value);
          if (phosphorSel && PHOSPHOR_THEME_KEYS[head]) {
            phosphorSel.innerHTML = phosphorThemeOptions(head, existing ? existing.avatar_config : "");
          }
          syncModalAvatarPreview();
        });
      }
      if (phosphorSel) phosphorSel.addEventListener("change", syncModalAvatarPreview);
      const gePresetSel = root.querySelector("#bot-ge-preset");
      if (gePresetSel) {
        gePresetSel.addEventListener("change", () => {
          const p = GOLDENEYE_PRESETS[gePresetSel.value];
          if (p) {
            const sh = root.querySelector("#bot-ge-shape");
            const ec = root.querySelector("#bot-ge-eye-color");
            if (sh && p.shape) sh.value = p.shape;
            if (ec && p.eyeColor) ec.value = p.eyeColor;
          }
          syncModalAvatarPreview();
        });
      }
      for (const sel of ["#bot-ge-shape", "#bot-ge-eye-color", "#bot-ge-texture", "#bot-ge-torso-preset", "#bot-ge-torso-style", "#bot-ge-torso-texture", '[name="ge_nearest"]', '[name="ge_snap_dither"]']) {
        const inp = root.querySelector(sel);
        if (inp) {
          inp.addEventListener("change", syncModalAvatarPreview);
          if (inp.tagName === "INPUT" && inp.type !== "checkbox") {
            inp.addEventListener("input", syncModalAvatarPreview);
          }
        }
      }
      // Ratchet customization studio: every change live-previews at 60 FPS.
      const syncRatchetSvgStatus = () => {
        const statusEl = root.querySelector("#bot-rat-svg-status");
        if (!statusEl) return;
        const ta = root.querySelector("#bot-rat-chest-svg");
        const text = ta ? ta.value.trim() : "";
        if (!text) {
          statusEl.textContent = "Paste or upload an SVG (<path>, <polygon>, <circle>, <rect>) ≤ 24 KB";
          return;
        }
        if (text.length > 24 * 1024) {
          statusEl.textContent = "SVG too large (≤ 24 KB)";
          return;
        }
        try {
          const beams = compileSvgToBeams(text, { R: 60 });
          statusEl.textContent = `✓ Compiled ${beams.length} phosphor beam segment${beams.length === 1 ? "" : "s"}`;
        } catch {
          statusEl.textContent = "SVG could not be compiled";
        }
      };
      const syncRatchetSubBoxes = () => {
        const chestSel = root.querySelector("#bot-rat-chest-style");
        const iconBox = root.querySelector("#bot-rat-icon-box");
        const svgBox = root.querySelector("#bot-rat-svg-box");
        if (chestSel && iconBox) iconBox.hidden = chestSel.value !== "icon";
        if (chestSel && svgBox) svgBox.hidden = chestSel.value !== "svg";
      };
      const ratPanelEl = root.querySelector("#bot-ratchet-panel");
      if (ratPanelEl) {
        for (const sel of ["#bot-rat-theme", "#bot-rat-head-shape", "#bot-rat-torso-shape", "#bot-rat-chest-style", "#bot-rat-chest-icon"]) {
          const inp = root.querySelector(sel);
          if (inp) {
            inp.addEventListener("change", () => {
              syncRatchetSubBoxes();
              syncModalAvatarPreview();
            });
          }
        }
        const themeSel = root.querySelector("#bot-rat-theme");
        if (themeSel) {
          themeSel.addEventListener("change", () => {
            const colorsWrap = root.querySelector(".rat-swatches");
            if (colorsWrap && colorsWrap.dataset.customColors !== "1") {
              const theme = RATCHET_THEMES.find((t) => t.id === themeSel.value);
              if (theme) {
                for (const inp of colorsWrap.querySelectorAll("input[data-rat-color]")) {
                  const hex = theme[inp.dataset.ratColor === "highlight" ? "highlightHex" : inp.dataset.ratColor + "Hex"];
                  if (hex) inp.value = hex;
                }
              }
            }
          });
        }
        for (const inp of ratPanelEl.querySelectorAll('input[data-rat-color]')) {
          inp.addEventListener("input", () => {
            const colorsWrap = root.querySelector(".rat-swatches");
            if (colorsWrap) colorsWrap.dataset.customColors = "1";
            syncModalAvatarPreview();
          });
        }
        const svgTa = root.querySelector("#bot-rat-chest-svg");
        if (svgTa) {
          svgTa.addEventListener("input", () => {
            syncRatchetSvgStatus();
            syncModalAvatarPreview();
          });
          syncRatchetSvgStatus();
        }
        const svgFile = root.querySelector("#bot-rat-svg-file");
        if (svgFile) {
          svgFile.addEventListener("change", () => {
            const file = svgFile.files && svgFile.files[0];
            if (!file) return;
            const reader = new FileReader();
            reader.onload = () => {
              const ta = root.querySelector("#bot-rat-chest-svg");
              if (ta) {
                ta.value = String(reader.result || "");
                ta.dispatchEvent(new Event("input"));
              }
            };
            reader.onerror = () => toast("Could not read the SVG file", "error");
            reader.readAsText(file);
            svgFile.value = "";
          });
        }
      }
      // Refresh the Phonon voice catalog while preserving the currently
      // selected voice (including a custom voice name not in the catalog).
      const refreshVoiceStyles = wireBotVoiceStyle(root, b);
      if (!isNew) wireBotAutosave(root.querySelector('form[data-form="bot"]'));
      fetchTtsVoices().then(() => {
        if (refreshVoiceStyles) refreshVoiceStyles();
        const sel = root.querySelector("#bot-tts-voice-select");
        if (!sel) return;
        const current = sel.value || "default";
        sel.innerHTML = renderVoiceOptions(current);
        sel.value = current;
      });
      const listEl = root.querySelector("#bot-skill-list");
      try {
        const params = new URLSearchParams({ pod_id: podId });
        if (existing) params.set("bot_id", existing.id);
        const res = await api(`/api/skills?${params}`);
        listEl.innerHTML = renderSkillChecks(res.skills || []);
        listEl.closest("[data-skill-section]").dataset.loaded = "1";
      } catch (e) {
        listEl.innerHTML = `<div class="muted small">${esc(e.message)}</div>`;
      }
    },
  });
}

// --- Global skills modal ----------------------------------------------------

function openGlobalSkills() {
  const admin = isAdmin();
  const body = `
    <div class="muted small" style="margin-bottom:12px">Global skills live on the Control Plane under /data/skills and are bind-mounted read-only into every Pod sandbox.${admin ? "" : " Global skills are managed by an instance administrator; you can still install Pod-level skills in Pod Settings."}</div>
    <div id="global-skill-list"><div class="muted small"><span class="spinner"></span> Loading…</div></div>
    ${admin ? `
    <form data-form="install-skill" data-scope="global" style="margin-top:16px; padding-top:14px; border-top:1px solid var(--border)">
      <div class="field-row">
        ${field("Git repo URL", `<input type="text" name="repo_url" placeholder="https://github.com/EnigmaCurry/agent-skills">`)}
        ${field("Ref (optional)", `<input type="text" name="ref" placeholder="main">`)}
      </div>
      <button type="submit" class="btn primary small">Install global skill repo</button>
    </form>` : ""}
    <div id="global-source-list" style="margin-top:14px"></div>`;

  openModal("Global Skills & Settings", body, {
    onMount: async (root) => {
      try {
        const res = await api("/api/skills");
        const skills = (res.skills || []).filter((s) => s.scope !== "bot");
        root.querySelector("#global-skill-list").innerHTML =
          `<div class="list">${skills
            .map(
              (s) => `<div class="list-item"><div class="grow"><div class="title">${esc(s.name)}</div><div class="sub">${esc(s.description || "")}</div></div><span class="badge">${esc(s.scope)}</span></div>`
            )
            .join("") || `<div class="muted small">No skills installed.</div>`}</div>`;
        root.querySelector("#global-source-list").innerHTML = `<div class="list">${renderSkillSources(
          (res.sources || []).filter((s) => s.scope === "global"),
          !admin
        )}</div>`;
      } catch (e) {
        root.querySelector("#global-skill-list").innerHTML = `<div class="muted small">${esc(e.message)}</div>`;
      }
    },
  });
}

// --- Schedules pane / modal -------------------------------------------------

function renderSchedulesListHtml(botId, scheds) {
  return `<div class="list">${(scheds || [])
    .map(
      (s) => `
          <div class="list-item">
            <div class="grow">
              <div class="title">${s.bot_kind === "task" ? `<span class="pill task-schedule-pill">Task #${esc(s.task_seq != null ? s.task_seq : "?")}</span> ` : ""}${esc(s.kind)} · <span class="mono">${esc(s.spec)}</span></div>
              ${s.task_title ? `<div class="sub">${esc(s.task_title)}</div>` : ""}
              <div class="sub">${esc(s.prompt || "")}</div>
              <div class="sub">next run: ${fmtDate(s.next_run_at)}${s.enabled ? "" : " (disabled)"}</div>
            </div>
            <button type="button" class="btn small danger" data-action="delete-schedule" data-bot-id="${escAttr(botId)}" data-schedule-id="${escAttr(s.id)}">Delete</button>
          </div>`
    )
    .join("") || `<div class="muted small">No schedules.</div>`}</div>`;
}

async function loadBotSchedulesPane(botId, root) {
  const host = (root || document).querySelector("#bot-schedules-list");
  if (!host) return;
  try {
    const scheds = await api(`/api/bots/${botId}/schedules`);
    host.innerHTML = renderSchedulesListHtml(botId, scheds);
  } catch (e) {
    host.innerHTML = `<div class="muted small">${esc(e.message)}</div>`;
  }
}

async function openSchedules(botId) {
  openModal("Schedules", `<div class="muted small"><span class="spinner"></span> Loading…</div>`, {
    onMount: async (root) => {
      const body = root.querySelector(".modal-body");
      try {
        const scheds = await api(`/api/bots/${botId}/schedules`);
        body.innerHTML = renderSchedulesListHtml(botId, scheds);
      } catch (e) {
        body.innerHTML = `<div class="muted small">${esc(e.message)}</div>`;
      }
    },
  });
}

function activeSchedulesBotList(forceBotId) {
  const bots = allThreads().filter((b) => {
    const pod = findPodForBot(b.id);
    return pod && !isPodLocked(pod) && (Number(b.active_schedule_count) || 0) > 0;
  });
  const sel = selectedBot();
  const ordered = [];
  const seen = new Set();
  const push = (b) => {
    if (b && !seen.has(b.id)) {
      seen.add(b.id);
      ordered.push(b);
    }
  };
  if (forceBotId) push(findBot(forceBotId));
  if (sel && sel.id !== forceBotId) push(sel);
  for (const b of bots) push(b);
  return ordered;
}

function renderActiveSchedulesRows(rows) {
  if (!rows.length) return `<div class="muted small" style="padding:12px 4px; text-align:center">No active schedules.</div>`;
  return `<div class="list">${rows
    .map((r) =>
      r.error
        ? `<div class="list-item"><div class="grow"><div class="title">${esc(r.botName)}</div><div class="sub">${esc(r.s.prompt)}</div></div></div>`
        : `<div class="list-item">
            <div class="grow">
              <div class="title"><span class="pill">${esc(r.podName)} / ${esc(r.botName)}</span> ${esc(r.s.kind)} · <span class="mono">${esc(r.s.spec)}</span></div>
              ${r.s.prompt ? `<div class="sub">${esc(r.s.prompt)}</div>` : ""}
              <div class="sub">next run: ${fmtDate(r.s.next_run_at)}</div>
            </div>
            <button type="button" class="btn small danger" data-action="delete-schedule" data-bot-id="${escAttr(r.b.id)}" data-schedule-id="${escAttr(r.s.id)}">Delete</button>
          </div>`
    )
    .join("")}</div>`;
}

async function openActiveSchedulesModal(forceBotId) {
  const bots = activeSchedulesBotList(forceBotId);
  openModal("Active Schedules", `<div class="muted small"><span class="spinner"></span> Loading active schedules…</div>`, {
    onMount: async (root) => {
      const body = root.querySelector(".modal-body");
      const rows = [];
      for (const b of bots) {
        const pod = findPodForBot(b.id);
        const podName = pod ? pod.display_name || pod.slug : "";
        let botName = botLabel(b) || b.id;
        if (isTaskBot(b)) {
          const par = findParentBot(b.id);
          botName = (par ? botLabel(par) + " › " : "") + botLabel(b);
        }
        try {
          const res = await api(`/api/bots/${encodeURIComponent(b.id)}/schedules`);
          const scheds = Array.isArray(res) ? res : res && res.schedules ? res.schedules : [];
          const active = scheds.filter((s) => s.enabled !== false);
          b.active_schedule_count = active.length;
          for (const s of active) rows.push({ b, s, podName, botName });
        } catch (e) {
          rows.push({ b, s: { kind: "error", spec: "", prompt: e.message || String(e), next_run_at: "" }, podName, botName, error: true });
        }
      }
      renderHeader();
      body.innerHTML = renderActiveSchedulesRows(rows);
    },
  });
}

// ---------------------------------------------------------------------------
// 9c. Zero-Knowledge Vault Security (WebAuthn PRF + Offline Recovery Key)
// ---------------------------------------------------------------------------

let unlockModalCallback = null;
let unlockModalPodId = "";
let unlockModalMode = "webauthn"; // webauthn | recovery
let unlockInflight = false;
let securityStatus = null; // latest /api/security/status payload (used by fido passkey actions)

function b64UrlToBuf(s) {
  const norm = String(s || "").trim().replace(/-/g, "+").replace(/_/g, "/");
  const pad = norm + "=".repeat((4 - (norm.length % 4)) % 4);
  const bin = atob(pad);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

function bufToB64Url(buf) {
  if (!buf) return "";
  const bytes = buf instanceof Uint8Array ? buf : new Uint8Array(buf);
  let bin = "";
  for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]);
  return btoa(bin).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

// `b64LooseToBuf` decodes Go's standard base64 (`+`, `/`, `=` padding) while also
// tolerating base64url (`-`, `_`, no padding) and stray whitespace. It is used
// for every VaultConfig field (public_key_b64, recovery_salt_b64,
// recovery_wrapped_key, wrapped_key, sealed_key_b64) which Go emits in STANDARD
// base64 — never confuse it with b64UrlToBuf (credential_id / prf_salt_b64).
function b64LooseToBuf(s) {
  const norm = String(s || "")
    .replace(/\s+/g, "")
    .replace(/-/g, "+")
    .replace(/_/g, "/");
  const pad = norm + "=".repeat((4 - (norm.length % 4)) % 4);
  const bin = atob(pad);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

// `bufToB64Std` encodes STANDARD base64 with `=` padding, matching Go's
// base64.StdEncoding (used for the sealed archive-key ECIES envelope).
function bufToB64Std(buf) {
  if (!buf) return "";
  const bytes = buf instanceof Uint8Array ? buf : new Uint8Array(buf);
  let bin = "";
  for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]);
  return btoa(bin);
}

function decodeCreationOptions(pk) {
  const opts = {
    ...pk,
    challenge: b64UrlToBuf(pk.challenge),
    user: { ...pk.user, id: b64UrlToBuf(pk.user.id) },
    excludeCredentials: (pk.excludeCredentials || []).map((c) => ({
      ...c,
      id: b64UrlToBuf(c.id),
    })),
  };
  if (pk.extensions && pk.extensions.prf && pk.extensions.prf.eval && pk.extensions.prf.eval.first) {
    opts.extensions = {
      ...pk.extensions,
      prf: {
        eval: { first: b64UrlToBuf(pk.extensions.prf.eval.first) },
      },
    };
  }
  return opts;
}

function decodeRequestOptions(pk) {
  const opts = {
    ...pk,
    challenge: b64UrlToBuf(pk.challenge),
    allowCredentials: (pk.allowCredentials || []).map((c) => ({
      ...c,
      id: b64UrlToBuf(c.id),
    })),
  };
  if (pk.extensions && pk.extensions.prf && pk.extensions.prf.eval && pk.extensions.prf.eval.first) {
    opts.extensions = {
      ...pk.extensions,
      prf: {
        eval: { first: b64UrlToBuf(pk.extensions.prf.eval.first) },
      },
    };
  }
  return opts;
}

function extractPRFOutput(cred) {
  if (!cred || typeof cred.getClientExtensionResults !== "function") return { enabled: null, output: "" };
  const ext = cred.getClientExtensionResults() || {};
  const prf = ext.prf;
  if (!prf) return { enabled: null, output: "" };
  const first = prf.results && prf.results.first;
  return {
    enabled: typeof prf.enabled === "boolean" ? prf.enabled : null,
    output: first ? bufToB64Url(first) : "",
  };
}

function serializeRegistration(cred) {
  const resp = cred.response;
  const transports = typeof resp.getTransports === "function" ? resp.getTransports() : [];
  return {
    id: cred.id,
    raw_id: bufToB64Url(cred.rawId),
    type: cred.type || "public-key",
    client_data_json: bufToB64Url(resp.clientDataJSON),
    attestation_object: bufToB64Url(resp.attestationObject),
    transports: Array.isArray(transports) ? transports : [],
  };
}

function serializeAssertion(cred) {
  const resp = cred.response;
  return {
    id: cred.id,
    raw_id: bufToB64Url(cred.rawId),
    type: cred.type || "public-key",
    client_data_json: bufToB64Url(resp.clientDataJSON),
    authenticator_data: bufToB64Url(resp.authenticatorData),
    signature: bufToB64Url(resp.signature),
    user_handle: resp.userHandle ? bufToB64Url(resp.userHandle) : "",
  };
}

function activeStepUpToken() {
  if (state.stepUpToken && Date.now() < state.stepUpExpiresAt - 5000) {
    return state.stepUpToken;
  }
  state.stepUpToken = "";
  state.stepUpExpiresAt = 0;
  return "";
}

async function refreshMeSilent() {
  try {
    updateMe(await api("/api/me"));
    renderHeader();
    syncTwaPttArm();
  } catch {
    /* ignore */
  }
}

function isAdmin() {
  return Boolean(state.me && state.me.role === "admin");
}

function displayNameForMe(me = state.me) {
  if (!me) return "…";
  return me.display_name || me.username || me.user || "…";
}

function updateMe(me) {
  state.me = me;
  // Bots' own avatar shaders run only where the server allows them.
  avatarTV.setShadersAllowed(Boolean(me && me.avatar_shaders_enabled));
  state.authMode = (me && me.auth_mode) || "proxy";
  state.podPreviewEnabled = Boolean(me && me.preview_enabled);
}

async function runWebAuthnPRFAssertion() {
  if (!(window.PublicKeyCredential && navigator.credentials && navigator.credentials.get)) {
    throw new Error("WebAuthn is unavailable in this browser context (requires HTTPS or localhost).");
  }
  const begin = await api("/api/security/webauthn/authenticate/begin", { method: "POST", body: {} });
  const cred = await navigator.credentials.get({ publicKey: decodeRequestOptions(begin.public_key) });
  if (!cred) throw new Error("Security key touch was cancelled.");
  const { output } = extractPRFOutput(cred);
  if (!output) {
    throw new Error("Security key did not return WebAuthn PRF key material. Ensure your key supports FIDO2 hmac-secret or use your Offline Recovery Key.");
  }
  return {
    method: "webauthn",
    challenge_id: begin.challenge_id,
    credential: serializeAssertion(cred),
    prf_output: output,
  };
}

async function sendWebAuthnWithAutoMigrate(url, method, proof, onStatus) {
  let res = await api(url, { method, body: proof });
  if (res && res.pin_migration && res.pin_migration.public_key) {
    const msg = "One-time upgrade: enter your security key PIN one final time to switch to PIN-free touch unlock…";
    if (onStatus) onStatus(msg);
    else toast(msg);
    const cred2 = await navigator.credentials.get({ publicKey: decodeRequestOptions(res.pin_migration.public_key) });
    if (!cred2) throw new Error("Security key PIN confirmation was cancelled.");
    const prf2 = extractPRFOutput(cred2);
    if (!prf2.output) {
      throw new Error("Security key did not return WebAuthn PRF output during migration.");
    }
    if (onStatus) onStatus("Saving touch-only encryption slot…");
    res = await api(url, {
      method,
      body: {
        method: "webauthn",
        challenge_id: res.pin_migration.challenge_id,
        migration_id: res.pin_migration.migration_id,
        credential: serializeAssertion(cred2),
        prf_output: prf2.output,
      },
    });
    toast("Security key upgraded to touch-only unlock (no PIN needed from now on)", "ok");
  }
  return res;
}

async function postWebAuthnWithAutoMigrate(url, proof, onStatus) {
  return sendWebAuthnWithAutoMigrate(url, "POST", proof, onStatus);
}

async function enrollWebAuthnPRFKey(name, stepUpToken, onStatus, requirePin = false) {
  if (!(window.PublicKeyCredential && navigator.credentials && navigator.credentials.create)) {
    throw new Error("WebAuthn is unavailable in this browser context (requires HTTPS or localhost).");
  }
  if (onStatus) onStatus("Touch your FIDO2 security key to register it…");
  const begin = await api("/api/security/webauthn/register/begin", {
    method: "POST",
    body: { name, step_up_token: stepUpToken || "", require_pin: Boolean(requirePin) },
  });
  const created = await navigator.credentials.create({ publicKey: decodeCreationOptions(begin.public_key) });
  if (!created) throw new Error("Hardware key registration was cancelled.");
  const prf1 = extractPRFOutput(created);
  if (prf1.enabled === false) {
    throw new Error("This security key does not support the WebAuthn PRF (hmac-secret) extension required for hardware volume encryption. Use a FIDO2 key such as a YubiKey 5.");
  }
  let fin = await api("/api/security/webauthn/register/finish", {
    method: "POST",
    body: {
      challenge_id: begin.challenge_id,
      name,
      step_up_token: stepUpToken || "",
      prf_output: prf1.output || "",
      credential: serializeRegistration(created),
    },
  });
  if (fin && fin.activation_required) {
    if (onStatus) onStatus("Touch your security key once more to derive its hardware encryption slot…");
    const asserted = await navigator.credentials.get({ publicKey: decodeRequestOptions(fin.public_key) });
    if (!asserted) throw new Error("Second touch cancelled before PRF slot could be initialized.");
    const prf2 = extractPRFOutput(asserted);
    if (!prf2.output) {
      throw new Error(
        "Security key did not emit WebAuthn PRF (hmac-secret) output. Ensure this is a FIDO2 key (YubiKey 5 firmware 5.2+ or SoloKey, not U2F-only YubiKey 4/NEO), FIDO2 is enabled with a PIN configured ('ykman fido info'), and Firefox is v139+ with security.webauthn.ctap2=true."
      );
    }
    fin = await api("/api/security/webauthn/register/activate", {
      method: "POST",
      body: {
        pending_id: fin.pending_id,
        challenge_id: fin.challenge_id,
        step_up_token: stepUpToken || "",
        prf_output: prf2.output,
        credential: serializeAssertion(asserted),
      },
    });
  }
  return fin;
}

async function ensureStepUpViaTouchOrPrompt() {
  const existing = activeStepUpToken();
  if (existing) return existing;
  if (state.me && state.me.webauthn_count > 0) {
    try {
      toast("Touch an existing hardware key to authorize this security change…");
      const proof = await runWebAuthnPRFAssertion();
      const res = await postWebAuthnWithAutoMigrate("/api/security/step-up", proof);
      state.stepUpToken = res.step_up_token;
      state.stepUpExpiresAt = new Date(res.expires_at).getTime();
      return state.stepUpToken;
    } catch (err) {
      const rk = prompt(`${err.message}\n\nOr paste your Offline Recovery Key (RATCHET-RK-…) to authorize:`);
      if (!rk || !rk.trim()) throw err;
      const res = await api("/api/security/step-up", {
        method: "POST",
        body: { method: "recovery", recovery_key: rk.trim() },
      });
      state.stepUpToken = res.step_up_token;
      state.stepUpExpiresAt = new Date(res.expires_at).getTime();
      return state.stepUpToken;
    }
  }
  const rk = prompt("Enter your Offline Recovery Key (RATCHET-RK-…) to authorize this security change:");
  if (!rk || !rk.trim()) throw new Error("Authorization cancelled.");
  const res = await api("/api/security/step-up", {
    method: "POST",
    body: { method: "recovery", recovery_key: rk.trim() },
  });
  state.stepUpToken = res.step_up_token;
  state.stepUpExpiresAt = new Date(res.expires_at).getTime();
  return state.stepUpToken;
}

function renderSecurityModalBody(sec) {
  const keys = sec.webauthn || [];
  const initialized = Boolean(sec.vault_initialized);
  const fidoMode = state.authMode === "fido" || sec.auth_mode === "fido";
  const loginKeyCount = keys.filter((k) => k.can_login).length;
  const rkBanner = state.oneTimeRecoveryKey
    ? `
      <div class="vault-recovery-reveal">
        <div class="vault-recovery-title">⚠ Save Your Offline Recovery Key Now</div>
        <div class="small" style="margin:4px 0 8px">
          Ratchet uses strict zero-knowledge encryption and <b>never stores a copy of this key</b>. If you lose all enrolled hardware security keys, this 256-bit recovery key is the <b>only</b> way to decrypt your encrypted Pod workspaces.
        </div>
        <div class="vault-recovery-code mono">${esc(state.oneTimeRecoveryKey)}</div>
        <div style="display:flex; gap:8px; margin-top:10px; flex-wrap:wrap">
          <button type="button" class="btn small primary" data-action="copy-recovery-key">Copy Recovery Key</button>
          <button type="button" class="btn small" data-action="download-recovery-key">↓ Download .txt</button>
          <button type="button" class="btn small ghost" style="margin-left:auto" data-action="dismiss-recovery-banner">I saved it offline</button>
        </div>
      </div>`
    : "";

  // In fido mode every key both signs in and unlocks the Vault. A key can
  // still be login-only (enrolled before the Vault existed, or re-enrolled with
  // a CLI token after losing all keys); it gets an "Enable Vault" button.
  const loginOnlyCount = keys.filter((k) => fidoMode && k.can_login && !k.vault_enabled).length;
  const keyList = keys.length
    ? `<div class="list">${keys
        .map((k) => {
          const lastLoginKey = Boolean(fidoMode && k.can_login && loginKeyCount <= 1);
          const loginOnly = Boolean(fidoMode && k.can_login && !k.vault_enabled);
          return `
          <div class="list-item">
            <div class="grow">
              <div class="title">🔑 ${esc(k.name || "Security Key")} ${loginOnly ? `<span class="badge cred-login">Login only</span>` : ""}</div>
              <div class="sub">Added ${esc(fmtDate(k.created_at))}${k.last_used_at ? " · Last used " + esc(fmtDate(k.last_used_at)) : ""}${k.user_verification === "required" ? " · PIN required" : ""}</div>
              ${loginOnly ? `<div class="small muted" style="margin-top:4px">This key signs you in but cannot unlock encrypted Pods yet.</div>` : ""}
              ${lastLoginKey ? `<div class="small muted" style="margin-top:4px">This is your only key, so it cannot be removed. Add a backup key first.</div>` : ""}
            </div>
            <div style="display:flex; gap:6px; align-items:center">
              ${loginOnly ? `<button type="button" class="btn small primary" data-action="enable-vault-key" data-cred-id="${escAttr(k.id)}">Enable Vault</button>` : ""}
              <button type="button" class="btn small danger" data-action="delete-webauthn-key" data-cred-id="${escAttr(k.id)}" ${lastLoginKey ? `disabled title="Cannot remove your only key"` : ""}>Remove</button>
            </div>
          </div>`;
        })
        .join("")}</div>`
    : `<div class="muted small">No security keys registered yet. Register your YubiKey 5 / SoloKey / FIDO2 key below.</div>`;
  // Adding keys needs an existing Vault key to authorize it; with only
  // login-only keys, enable the Vault on one of them first.
  const canAddKey = !(fidoMode && !initialized && keys.length > 0);
  const vaultNote = !canAddKey
    ? `<div class="small muted" style="margin-top:10px">Encrypted Pods need the Vault. Click <b>Enable Vault</b> on your key above (one touch). You will be shown a one-time offline recovery key to save.</div>`
    : loginOnlyCount
      ? `<div class="small muted" style="margin-top:10px">Click <b>Enable Vault</b> on login-only keys so every key can also unlock encrypted Pods.</div>`
      : "";

  const recoverySection = initialized
    ? `
      <div class="vault-card" style="margin-top:14px">
        <div style="display:flex; align-items:center; justify-content:space-between; gap:10px; flex-wrap:wrap">
          <div>
            <div style="font-weight:600">🛡 Offline 256-Bit Recovery Key</div>
            <div class="small muted">
              ${sec.recovery_key_active ? "Active" : "Not configured"}${sec.recovery_rotated_at ? " · Generated " + esc(fmtDate(sec.recovery_rotated_at)) : ""}
            </div>
          </div>
          <button type="button" class="btn small" data-action="rotate-recovery-key">↻ Rotate Recovery Key</button>
        </div>
      </div>`
    : "";

  const fidoSections = fidoMode
    ? `
    <div class="vault-card" style="margin-top:14px">
      <div style="display:flex; align-items:center; justify-content:space-between; gap:10px; flex-wrap:wrap">
        <div style="font-weight:600">🖥 Active Sessions</div>
        <button type="button" class="btn small" data-action="sign-out-others">Sign out other devices</button>
      </div>
      <div id="active-sessions-list" class="muted small" style="margin-top:10px"><span class="spinner"></span> Loading…</div>
    </div>`
    : "";

  return `
    <div class="muted small" style="margin-bottom:12px">
      ${fidoMode ? "Your security keys sign you in and unlock encrypted Pods." : "Your security keys unlock encrypted Pods."} Keep a backup key and your offline recovery key somewhere safe: Ratchet cannot decrypt locked Pods without one of them.
    </div>
    ${rkBanner}
    <div class="vault-card">
      <div style="font-weight:600; margin-bottom:8px">🔑 Security Keys</div>
      ${keyList}
      ${vaultNote}
      ${
        canAddKey
          ? `<form data-form="register-webauthn" style="margin-top:12px; padding-top:12px; border-top:1px solid var(--border)">
        <div style="display:flex; gap:8px; align-items:flex-end; flex-wrap:wrap">
          <div class="grow" style="min-width:200px">
            ${field("Key label", `<input type="text" name="key_name" placeholder="${keys.length ? "Backup YubiKey 5" : "Primary YubiKey 5C"}">`)}
          </div>
          <button type="submit" class="btn primary" style="margin-bottom:12px" id="webauthn-reg-btn">+ ${keys.length ? "Add Backup Key" : "Add Key"}</button>
        </div>
        <details class="small muted" style="margin-top:2px">
          <summary>Advanced</summary>
          <label class="toggle" style="margin-top:6px">
            <input type="checkbox" name="require_pin">
            <span class="track"></span>
            <span class="label small muted">Always require the key's FIDO2 PIN to unlock encrypted Pods (rejects keys without a PIN)</span>
          </label>
        </details>
        <div id="webauthn-reg-status" class="small muted" style="margin-top:6px"></div>
      </form>`
          : ""
      }
    </div>
    ${recoverySection}
    ${fidoSections}
    <div class="vault-card" style="margin-top:14px">
      <div style="display:flex; align-items:center; justify-content:space-between; gap:10px; flex-wrap:wrap">
        <div>
          <div style="font-weight:600">🔓 Encrypted Workspace Archives (<code>.7z.fido</code>)</div>
          <div class="small muted">
            Workspace exports are encrypted in your browser via WebAuthn PRF and bound strictly to the single FIDO2 key touched during export.
          </div>
        </div>
        <button type="button" class="btn small" data-action="open-decrypt-archive">🔓 Decrypt .7z.fido Archive…</button>
      </div>
    </div>`;
}

async function openSecurityModal() {
  openModal("Security", `<div class="muted small"><span class="spinner"></span> Loading…</div>`, {
    onMount: async (root) => {
      await reloadSecurityModalBody(root);
    },
  });
}

async function reloadSecurityModalBody(root) {
  const bodyEl = (root || $("#modal-root")).querySelector(".modal-body");
  if (!bodyEl) return;
  try {
    const sec = await api("/api/security/status");
    securityStatus = sec;
    await refreshMeSilent();
    bodyEl.innerHTML = renderSecurityModalBody(sec);
    if (state.authMode === "fido" || sec.auth_mode === "fido") {
      void reloadActiveSessions();
    }
  } catch (e) {
    bodyEl.innerHTML = `<div class="muted small">${esc(e.message)}</div>`;
  }
}

function summarizeUserAgent(ua) {
  const s = String(ua || "").trim();
  if (!s) return "Unknown device";
  let browser = s;
  if (/Edg\//.test(s)) browser = "Microsoft Edge";
  else if (/Chrome\//.test(s) && !/Chromium\//.test(s)) browser = "Chrome";
  else if (/Firefox\//.test(s)) browser = "Firefox";
  else if (/Safari\//.test(s) && !/Chrome\//.test(s)) browser = "Safari";
  else if (/Chromium\//.test(s)) browser = "Chromium";
  let os = "";
  if (/Android/.test(s)) os = "Android";
  else if (/iPhone|iPad|iOS/.test(s)) os = "iOS";
  else if (/Windows/.test(s)) os = "Windows";
  else if (/Mac OS X|Macintosh/.test(s)) os = "macOS";
  else if (/Linux/.test(s)) os = "Linux";
  return os ? `${browser} · ${os}` : browser;
}

function renderActiveSessions(sessions) {
  if (!sessions || !sessions.length) {
    return `<div class="muted small">No other active sessions.</div>`;
  }
  return `<div class="list">${sessions
    .map((s) => {
      const ua = summarizeUserAgent(s.user_agent);
      return `
    <div class="list-item">
      <div class="grow">
        <div class="title">${s.current ? "🟢 This device" : `💻 ${esc(ua)}`}</div>
        <div class="sub">${esc(ua)}${s.ip ? " · " + esc(s.ip) : ""} · Last seen ${esc(fmtDate(s.last_seen_at))} · Expires ${esc(fmtDate(s.expires_at))}</div>
      </div>
      <div style="display:flex; gap:6px; align-items:center">
        ${s.current ? `<span class="badge cred-current">Current</span>` : `<button type="button" class="btn small danger" data-action="revoke-session" data-session-id="${escAttr(s.id)}">Revoke</button>`}
      </div>
    </div>`;
    })
    .join("")}</div>`;
}

async function reloadActiveSessions() {
  const host = $("#active-sessions-list");
  if (!host) return;
  try {
    const data = await api("/api/auth/sessions");
    host.innerHTML = renderActiveSessions(data && data.sessions ? data.sessions : []);
  } catch (e) {
    host.innerHTML = `<div class="muted small">${esc(e.message)}</div>`;
  }
}

async function signOut() {
  try {
    await api("/api/auth/logout", { method: "POST", body: {} });
  } catch {
    /* the server clears the session cookie regardless; keep navigating */
  }
  location.replace("/login");
}

async function revokeSession(sessionId) {
  if (!sessionId) return;
  if (!confirm("Sign out this device?")) return;
  try {
    await api(`/api/auth/sessions/${encodeURIComponent(sessionId)}`, { method: "DELETE" });
    toast("Session revoked", "ok");
    await reloadActiveSessions();
  } catch (e) {
    toast(e.message || String(e), "error");
  }
}

async function signOutOtherDevices() {
  if (!confirm("Sign out all other devices?")) return;
  try {
    await api("/api/auth/sessions/others", { method: "DELETE" });
    toast("Other devices signed out", "ok");
    await reloadActiveSessions();
  } catch (e) {
    toast(e.message || String(e), "error");
  }
}

async function handleRegisterWebAuthnForm(form) {
  const fd = new FormData(form);
  const name = String(fd.get("key_name") || "").trim() || "Security Key";
  const requirePinCb = form.querySelector('[name="require_pin"]');
  const requirePin = Boolean(requirePinCb && requirePinCb.checked);
  const btn = form.querySelector("#webauthn-reg-btn");
  const statusEl = form.querySelector("#webauthn-reg-status");
  const setStatus = (msg) => {
    if (statusEl) statusEl.textContent = msg || "";
  };
  if (btn) btn.disabled = true;
  try {
    let stepTok = "";
    if (state.me && state.me.vault_initialized) {
      setStatus("Authorize with an existing hardware key or offline recovery key…");
      stepTok = await ensureStepUpViaTouchOrPrompt();
    }
    const fin = await enrollWebAuthnPRFKey(name, stepTok, setStatus, requirePin);
    if (fin && fin.recovery_key) {
      state.oneTimeRecoveryKey = fin.recovery_key;
    }
    toast("Hardware security key enrolled", "ok");
    await reloadSecurityModalBody($("#modal-root"));
  } catch (e) {
    setStatus("");
    toast(e.message || String(e), "error");
  } finally {
    if (btn) btn.disabled = false;
  }
}

// Adds a Vault slot to a login-only key with one touch. Creates the Vault (and
// shows the one-time recovery key) if none exists yet; otherwise an existing
// Vault key or the recovery key authorizes it first.
async function enableVaultOnKey(credId) {
  if (!(window.PublicKeyCredential && navigator.credentials && navigator.credentials.get)) {
    toast("WebAuthn is unavailable in this browser context (requires HTTPS or localhost).", "error");
    return;
  }
  try {
    let stepTok = "";
    if (state.me && state.me.vault_initialized) {
      stepTok = await ensureStepUpViaTouchOrPrompt();
    }
    const base = `/api/security/webauthn/${encodeURIComponent(credId)}/enable-vault`;
    const begin = await api(`${base}/begin`, { method: "POST", body: { step_up_token: stepTok } });
    toast("Touch this security key to enable the Vault on it…");
    const cred = await navigator.credentials.get({ publicKey: decodeRequestOptions(begin.public_key) });
    if (!cred) throw new Error("Security key touch was cancelled.");
    const { output } = extractPRFOutput(cred);
    if (!output) {
      throw new Error("Security key did not return WebAuthn PRF output. Ensure it supports FIDO2 hmac-secret (e.g. YubiKey 5).");
    }
    const res = await api(`${base}/finish`, {
      method: "POST",
      body: {
        challenge_id: begin.challenge_id,
        credential: serializeAssertion(cred),
        prf_output: output,
        step_up_token: stepTok,
      },
    });
    if (res && res.recovery_key) {
      state.oneTimeRecoveryKey = res.recovery_key;
    }
    toast("Vault enabled on this key", "ok");
    await reloadSecurityModalBody($("#modal-root"));
  } catch (e) {
    toast(e.message || String(e), "error");
  }
}

async function deleteWebAuthnKey(credId) {
  if (!confirm("Remove this security key? It will no longer sign you in or unlock encrypted Pods.")) return;
  try {
    const stepTok = await ensureStepUpViaTouchOrPrompt();
    await api(`/api/security/webauthn/${encodeURIComponent(credId)}`, {
      method: "DELETE",
      body: { step_up_token: stepTok },
    });
    toast("Hardware key removed", "ok");
    await reloadSecurityModalBody($("#modal-root"));
  } catch (e) {
    toast(e.message || String(e), "error");
  }
}

async function upgradeWebAuthnTouchOnly() {
  try {
    toast("Touch your security key to upgrade it to PIN-free touch unlock…");
    const proof = await runWebAuthnPRFAssertion();
    const res = await postWebAuthnWithAutoMigrate("/api/security/step-up", proof);
    if (res && res.step_up_token) {
      state.stepUpToken = res.step_up_token;
      state.stepUpExpiresAt = new Date(res.expires_at).getTime();
    }
    await reloadSecurityModalBody($("#modal-root"));
  } catch (e) {
    toast(e.message || String(e), "error");
  }
}

async function rotateRecoveryKey() {
  if (!confirm("Generate a new Offline Recovery Key? Your previous recovery key will stop working immediately.")) return;
  try {
    let res;
    if (state.me && state.me.webauthn_count > 0) {
      try {
        toast("Touch your hardware security key to rotate the Offline Recovery Key…");
        const proof = await runWebAuthnPRFAssertion();
        res = await postWebAuthnWithAutoMigrate("/api/security/recovery/rotate", proof);
      } catch (err) {
        const rk = prompt(`${err.message}\n\nOr enter your current Offline Recovery Key (RATCHET-RK-…):`);
        if (!rk || !rk.trim()) return;
        res = await api("/api/security/recovery/rotate", {
          method: "POST",
          body: { method: "recovery", recovery_key: rk.trim() },
        });
      }
    } else {
      const rk = prompt("Enter your current Offline Recovery Key (RATCHET-RK-…):");
      if (!rk || !rk.trim()) return;
      res = await api("/api/security/recovery/rotate", {
        method: "POST",
        body: { method: "recovery", recovery_key: rk.trim() },
      });
    }
    if (res && res.recovery_key) {
      state.oneTimeRecoveryKey = res.recovery_key;
      toast("New Offline Recovery Key generated — save it now", "ok");
      await reloadSecurityModalBody($("#modal-root"));
    }
  } catch (e) {
    toast(e.message || String(e), "error");
  }
}

function renderUnlockPodBody(pod) {
  const hasHW = Boolean(state.me && state.me.webauthn_count > 0);
  const mode = hasHW ? unlockModalMode : "recovery";
  const hrs = Number(((pod.auto_lock_seconds || 43200) / 3600).toFixed(1));
  return `
    <div class="muted small" style="margin-bottom:14px">
      Unlock <b>${esc(pod.display_name || pod.slug)}</b> into Control Plane RAM (auto-locks ${hrs}h after authentication or on daemon restart).
    </div>
    ${
      mode === "webauthn"
        ? `
      <div class="unlock-touch-card">
        <div class="unlock-touch-icon">🔑</div>
        <div id="unlock-touch-status" class="unlock-touch-status">Choose how to unlock this encrypted Pod:</div>
        <div style="display:flex; gap:8px; justify-content:center; margin-top:12px; flex-wrap:wrap">
          <button type="button" class="btn primary" id="unlock-touch-btn" data-action="unlock-touch-again">Touch Security Key</button>
          <button type="button" class="btn ghost small" data-action="unlock-switch-mode" data-mode="recovery">Use Offline Recovery Key</button>
        </div>
      </div>`
        : `
      <form data-form="unlock-pod-recovery" data-pod-id="${escAttr(pod.id)}">
        ${field(
          "Offline Recovery Key",
          `<input type="password" name="recovery_key" id="unlock-recovery-input" class="mono" autocomplete="off" spellcheck="false" placeholder="RATCHET-RK-XXXX-XXXX-…">`,
          "256-bit offline recovery key saved when your Vault was initialized"
        )}
        <div style="display:flex; gap:8px; justify-content:space-between; align-items:center; margin-top:12px">
          ${hasHW ? `<button type="button" class="btn ghost small" data-action="unlock-switch-mode" data-mode="webauthn">← Use Hardware Key</button>` : `<span></span>`}
          <button type="submit" class="btn primary">${POD_UNLOCKED_EMOJI} Unlock Pod</button>
        </div>
      </form>`
    }`;
}

function openUnlockPodModal(podId, onUnlocked) {
  const pod = state.pods.find((p) => p.id === podId);
  if (!pod) return;
  unlockModalPodId = podId;
  unlockModalCallback = typeof onUnlocked === "function" ? onUnlocked : null;
  unlockModalMode = state.me && state.me.webauthn_count > 0 ? "webauthn" : "recovery";
  unlockInflight = false;

  openModal(`${POD_LOCKED_EMOJI} Unlock Pod · ${pod.display_name || pod.slug}`, renderUnlockPodBody(pod), {
    onMount: () => {
      if (unlockModalMode === "webauthn") {
        const btn = $("#unlock-touch-btn");
        if (btn) btn.focus();
      } else {
        const inp = $("#unlock-recovery-input");
        if (inp) inp.focus();
      }
    },
  });
}

function resetUnlockedWorkspaceState(podId) {
  const ws = getWsState(podId);
  cancelWorkspaceAutoRefresh(ws);
  closeWorkspaceFile(ws);
  ws.locked = false;
  ws.rootError = "";
  ws.hydratedTree = false;
  ws.hydratingTree = false;
  ws.dirEntries.clear();
  ws.dirErrors.clear();
  ws.loadingDirs.clear();
  ws.pendingTarget = null;
  ws._revealPath = null;
  return ws;
}

function applyUnlockedPodState(podId, res) {
  const pod = state.pods.find((p) => p.id === podId);
  if (pod) {
    pod.locked = false;
    if (res && res.vm_status) pod.vm_status = res.vm_status;
    else if (pod.vm_status) {
      pod.vm_status.locked = false;
      if (pod.vm_status.state === "locked") pod.vm_status.state = "reaped";
    }
  }
  resetUnlockedWorkspaceState(podId);
  state.closedPods.delete(podId);
  persistClosedPods();

  // Re-fetch the unlocked Pod's decrypted env_json, bot env_json, and latest_reply_seq.
  void api(`/api/pods/${encodeURIComponent(podId)}`)
    .then((fresh) => {
      const pNow = state.pods.find((p) => p.id === podId);
      if (!pNow || !fresh || isPodLocked(pNow)) return;
      pNow.env = fresh.env || {};
      if (Array.isArray(fresh.bots)) {
        pNow.bots = fresh.bots;
        for (const b of pNow.bots) applyBotState(b.id, b.state, b.current_activity, b.state_seq);
      }
      reconcileUnread();
      resetUnlockedWorkspaceState(podId);

      // If this Pod was the one being viewed (an unlocked bot, or the locked-Pod
      // lock screen), restore a bot selection and remount the decrypted thread.
      if ((!selectedBot() || state.selectedLockedPodId === podId) && activePodBots(pNow).length > 0) {
        const savedId = storageGet("ratchet.selectedBotId");
        const pick = (savedId && activePodBots(pNow).find((b) => b.id === savedId)) || activePodBots(pNow)[0];
        state.selectedLockedPodId = null;
        state.selectedBotId = pick.id;
        persistSelectedBot();
        state.threads.delete(pick.id);
        state.mountedBotId = null;
        renderSidebar();
        renderHeader();
        renderMain();
        loadThread(pick.id, { scroll: "bottom" });
        ensureSpeechHistoryLoaded(pick.id);
        syncWorkspacePane();
      } else {
        renderSidebar();
        const curSelPod = selectedPod();
        if (curSelPod && curSelPod.id === podId) syncWorkspacePane();
      }
    })
    .catch(() => {});
  renderSidebar();
  renderHeader();
}

async function triggerWebAuthnPodUnlock(podId) {
  if (unlockInflight) return;
  unlockInflight = true;
  const statusEl = $("#unlock-touch-status");
  const btn = $("#unlock-touch-btn");
  if (statusEl) statusEl.textContent = "Touch your blinking hardware security key…";
  if (btn) btn.disabled = true;
  try {
    const proof = await runWebAuthnPRFAssertion();
    if (statusEl) statusEl.textContent = "Decrypting Pod volume key…";
    const res = await postWebAuthnWithAutoMigrate(
      `/api/pods/${encodeURIComponent(podId)}/unlock`,
      proof,
      (msg) => {
        if (statusEl) statusEl.textContent = msg;
      }
    );
    applyUnlockedPodState(podId, res);
    const cb = unlockModalCallback;
    unlockModalCallback = null;
    closeModal();
    toast("Pod unlocked", "ok");
    if (cb) cb();
  } catch (e) {
    if (statusEl) statusEl.textContent = e.message || "Hardware key touch cancelled or failed.";
  } finally {
    unlockInflight = false;
    const b2 = $("#unlock-touch-btn");
    if (b2) b2.disabled = false;
  }
}

async function submitUnlockPodRecovery(form) {
  const podId = form.dataset.podId || unlockModalPodId;
  const fd = new FormData(form);
  const rk = String(fd.get("recovery_key") || "").trim();
  if (!rk) {
    toast("Enter your Offline Recovery Key", "error");
    return;
  }
  try {
    const res = await api(`/api/pods/${encodeURIComponent(podId)}/unlock`, {
      method: "POST",
      body: { method: "recovery", recovery_key: rk },
    });
    applyUnlockedPodState(podId, res);
    const cb = unlockModalCallback;
    unlockModalCallback = null;
    closeModal();
    toast("Pod unlocked with Offline Recovery Key", "ok");
    if (cb) cb();
  } catch (e) {
    toast(e.message || String(e), "error");
  }
}

async function lockPod(podId) {
  const pod = state.pods.find((p) => p.id === podId);
  if (!pod) return;
  try {
    const st = await api(`/api/pods/${encodeURIComponent(podId)}/lock`, { method: "POST" });
    pod.locked = true;
    if (st) pod.vm_status = st;
    purgeLockedPodClientState(podId);
    renderSidebar();
    const selPod = selectedPod();
    if (selPod && selPod.id === podId) {
      state.mountedBotId = null;
      renderMain();
      const ws = state.workspaceByPod.get(podId);
      if (ws) {
        ws.locked = true;
        ws.hydratedTree = false;
      }
      syncWorkspacePane();
      renderHeader();
    }
    if (podTop.podId === podId) {
      closeModal();
    } else {
      const modalRoot = $("#modal-root");
      const podForm = modalRoot && modalRoot.querySelector('form[data-form="pod"]');
      if (podForm && (!podForm.dataset.podId || podForm.dataset.podId === podId)) {
        closeModal();
      }
    }
    toast("Pod locked and volume key wiped from RAM", "ok");
  } catch (e) {
    toast(e.message || String(e), "error");
  }
}

// ---------------------------------------------------------------------------
// 9d. Encrypted Workspace Export (.7z) & WebAuthn PRF (.7z.fido) archives
// ---------------------------------------------------------------------------

const RFIDO7Z_MAGIC = new Uint8Array([0x52, 0x46, 0x49, 0x44, 0x4f, 0x37, 0x5a, 0x01]); // "RFIDO7Z\x01"
const FIDO7Z_CHUNK_SIZE = 1048576; // 1 MiB

function fido7zConcat(parts) {
  let total = 0;
  for (const p of parts) total += p.byteLength;
  const out = new Uint8Array(total);
  let off = 0;
  for (const p of parts) {
    out.set(p, off);
    off += p.byteLength;
  }
  return out;
}

function fido7zHeaderLen(u8) {
  return ((u8[8] << 24) | (u8[9] << 16) | (u8[10] << 8) | u8[11]) >>> 0;
}

function normalizeUserVerification(uv) {
  const s = String(uv || "").trim().toLowerCase();
  if (s === "required") return "required";
  if (s === "discouraged") return "discouraged";
  return "preferred";
}

// Mirrors the backend BuildAssertionOptions UV negotiation exactly: honor a
// non-"preferred" policy only when every allowed credential shares it.
function fido7zUvPolicy(creds) {
  let uv = "preferred";
  if (creds && creds.length > 0) {
    const first = normalizeUserVerification(creds[0].user_verification);
    let same = true;
    for (let i = 1; i < creds.length; i++) {
      if (normalizeUserVerification(creds[i].user_verification) !== first) {
        same = false;
        break;
      }
    }
    if (same) uv = first;
  }
  return uv;
}

function buildNonce(noncePrefix, chunkIndex, isFinal) {
  const nonce = new Uint8Array(12);
  nonce.set(noncePrefix, 0); // bytes 0..6
  nonce[7] = (chunkIndex >>> 24) & 0xff;
  nonce[8] = (chunkIndex >>> 16) & 0xff;
  nonce[9] = (chunkIndex >>> 8) & 0xff;
  nonce[10] = chunkIndex & 0xff;
  nonce[11] = isFinal ? 1 : 0;
  return nonce;
}

async function deriveFido7zKey(prfBytes, header, usage) {
  if (!prfBytes || prfBytes.byteLength < 32) {
    throw new Error("Invalid WebAuthn PRF output (expected at least 32 bytes).");
  }
  const salt = b64UrlToBuf(header.hkdf_salt);
  if (salt.byteLength < 16) {
    throw new Error("Invalid .7z.fido HKDF salt.");
  }
  const ikm = await crypto.subtle.importKey("raw", prfBytes, "HKDF", false, ["deriveKey"]);
  prfBytes.fill(0);
  const info = new TextEncoder().encode("ratchet-fido-7z-v1:" + header.rp_id + ":" + header.credential_id);
  return crypto.subtle.deriveKey(
    { name: "HKDF", hash: "SHA-256", salt, info },
    ikm,
    { name: "AES-GCM", length: 256 },
    false,
    [usage]
  );
}

// --- WebCrypto helpers for multi-key / offline-recovery .7z.fido archives -----

// Derives the raw 32-byte archive key (AES-256) from a WebAuthn PRF output and
// the header's hkdf_salt, bound to rp_id + credential_id. Identical HKDF inputs
// to deriveFido7zKey, but returns the raw key bytes so they can also be sealed
// to the Vault public key. Wipes `prfBytes`.
async function deriveFido7zArchiveKeyBytes(prfBytes, header) {
  if (!prfBytes || prfBytes.byteLength < 32) {
    throw new Error("Invalid WebAuthn PRF output (expected at least 32 bytes).");
  }
  const salt = b64UrlToBuf(header.hkdf_salt);
  if (salt.byteLength < 16) {
    throw new Error("Invalid .7z.fido HKDF salt.");
  }
  const ikm = await crypto.subtle.importKey("raw", prfBytes, "HKDF", false, ["deriveBits"]);
  prfBytes.fill(0);
  const info = new TextEncoder().encode("ratchet-fido-7z-v1:" + header.rp_id + ":" + header.credential_id);
  return new Uint8Array(await crypto.subtle.deriveBits({ name: "HKDF", hash: "SHA-256", salt, info }, ikm, 256));
}

// Imports a raw 32-byte key as an AES-256-GCM CryptoKey for a single usage.
async function importAesGcmKey(raw32, usage) {
  return crypto.subtle.importKey("raw", raw32, { name: "AES-GCM" }, false, [usage]);
}

// Derives an AES-256-GCM CryptoKey via HKDF-SHA-256 (extract + expand).
async function hkdfAesGcmKey(ikmBytes, saltBytes, infoBytes, usages) {
  const ikm = await crypto.subtle.importKey("raw", ikmBytes, "HKDF", false, ["deriveKey"]);
  return crypto.subtle.deriveKey(
    { name: "HKDF", hash: "SHA-256", salt: saltBytes, info: infoBytes },
    ikm,
    { name: "AES-GCM", length: 256 },
    false,
    usages || ["encrypt", "decrypt"]
  );
}

// ECIES-seals the 32-byte archive key to the user's 65-byte uncompressed P-256
// Vault public key: ephemeral P-256 ECDH + HKDF-SHA-256 + AES-256-GCM.
// Envelope = ephPub (65) || nonce (12) || ct (48) = 125 bytes, standard base64.
async function sealFido7zArchiveKeyToVaultPub(vaultPubB64, rpId, archiveKeyBytes32) {
  const pubRaw = b64LooseToBuf(vaultPubB64);
  if (pubRaw.byteLength !== 65 || pubRaw[0] !== 0x04) {
    throw new Error("Invalid Vault P-256 public key.");
  }
  const recipientPub = await crypto.subtle.importKey("raw", pubRaw, { name: "ECDH", namedCurve: "P-256" }, false, []);
  const ephPair = await crypto.subtle.generateKey({ name: "ECDH", namedCurve: "P-256" }, true, ["deriveBits"]);
  const ephPubBytes = new Uint8Array(await crypto.subtle.exportKey("raw", ephPair.publicKey));
  const shared = new Uint8Array(await crypto.subtle.deriveBits({ name: "ECDH", public: recipientPub }, ephPair.privateKey, 256));
  const eciesAesKey = await hkdfAesGcmKey(shared, ephPubBytes, new TextEncoder().encode("ratchet-fido-7z-ecies-v1:" + rpId), ["encrypt"]);
  shared.fill(0);
  const nonce = new Uint8Array(12);
  crypto.getRandomValues(nonce);
  const ct = new Uint8Array(
    await crypto.subtle.encrypt(
      { name: "AES-GCM", iv: nonce, additionalData: new TextEncoder().encode("fido7z-archive-key-v1:" + rpId), tagLength: 128 },
      eciesAesKey,
      archiveKeyBytes32
    )
  );
  return bufToB64Std(fido7zConcat([ephPubBytes, nonce, ct]));
}

// ECIES-unseals the archive key using the transiently unwrapped 32-byte P-256
// Vault private key (imported via JWK because WebCrypto forbids "raw" EC private
// key imports) + the 65-byte uncompressed public key for the x/y JWK fields.
async function unsealFido7zArchiveKeyWithVaultPriv(vaultPrivBytes32, vaultPubB64, rpId, sealedKeyB64) {
  const pubRaw = b64LooseToBuf(vaultPubB64);
  if (pubRaw.byteLength !== 65 || pubRaw[0] !== 0x04) {
    throw new Error("Invalid Vault P-256 public key.");
  }
  const jwk = {
    kty: "EC",
    crv: "P-256",
    x: bufToB64Url(pubRaw.subarray(1, 33)),
    y: bufToB64Url(pubRaw.subarray(33, 65)),
    d: bufToB64Url(vaultPrivBytes32),
  };
  const privKey = await crypto.subtle.importKey("jwk", jwk, { name: "ECDH", namedCurve: "P-256" }, false, ["deriveBits"]);

  const env = b64LooseToBuf(sealedKeyB64);
  if (env.byteLength < 125) throw new Error("Invalid sealed archive-key envelope.");
  const ephPubBytes = env.subarray(0, 65);
  const nonce = env.subarray(65, 77);
  const ct = env.subarray(77);

  const ephPub = await crypto.subtle.importKey("raw", ephPubBytes, { name: "ECDH", namedCurve: "P-256" }, false, []);
  const shared = new Uint8Array(await crypto.subtle.deriveBits({ name: "ECDH", public: ephPub }, privKey, 256));
  const eciesAesKey = await hkdfAesGcmKey(shared, ephPubBytes, new TextEncoder().encode("ratchet-fido-7z-ecies-v1:" + rpId), ["decrypt"]);
  shared.fill(0);
  const archiveKeyBytes = new Uint8Array(
    await crypto.subtle.decrypt(
      { name: "AES-GCM", iv: nonce, additionalData: new TextEncoder().encode("fido7z-archive-key-v1:" + rpId), tagLength: 128 },
      eciesAesKey,
      ct
    )
  );
  if (archiveKeyBytes.byteLength !== 32) throw new Error("Invalid archive-key length.");
  return archiveKeyBytes;
}

// Unwraps the 32-byte Vault private key from a hardware key's WebAuthn PRF slot.
// Matches Go vault.UnwrapVaultKeyWithPRF: HKDF-SHA-256 (ikm = PRF output,
// salt = utf8(credIdB64Url), info = "ratchet-vault-prf-v1:"+user) -> AES-GCM.
async function unwrapVaultPrivWithPRF(user, credIdB64Url, prfBytes32, wrappedKeyB64) {
  if (!prfBytes32 || prfBytes32.byteLength < 32) {
    throw new Error("Security key did not return WebAuthn PRF output.");
  }
  const kek = await hkdfAesGcmKey(prfBytes32.subarray(0, 32), new TextEncoder().encode(credIdB64Url), new TextEncoder().encode("ratchet-vault-prf-v1:" + user), ["decrypt"]);
  const raw = b64LooseToBuf(wrappedKeyB64);
  const iv = raw.subarray(0, 12);
  const ct = raw.subarray(12);
  const pt = new Uint8Array(
    await crypto.subtle.decrypt(
      { name: "AES-GCM", iv, additionalData: new TextEncoder().encode("ratchet-prf-slot-v1:" + user + ":" + credIdB64Url), tagLength: 128 },
      kek,
      ct
    )
  );
  if (pt.byteLength !== 32) throw new Error("Corrupted wrapped Vault key.");
  return pt;
}

const BASE32_ALPHABET = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567";

// RFC 4648 base32 (no padding) decoder matching Go's
// base32.StdEncoding.WithPadding(base32.NoPadding).
function base32DecodeNoPadding(s) {
  const out = [];
  for (let i = 0; i < s.length; i += 8) {
    const chunk = s.slice(i, i + 8);
    const v = [];
    for (let j = 0; j < chunk.length; j++) {
      const idx = BASE32_ALPHABET.indexOf(chunk[j]);
      if (idx < 0) throw new Error("Invalid Offline Recovery Key character.");
      v.push(idx);
    }
    if (v.length === 8) {
      out.push((v[0] << 3) | (v[1] >> 2));
      out.push((v[1] << 6) | (v[2] << 1) | (v[3] >> 4));
      out.push((v[3] << 4) | (v[4] >> 1));
      out.push((v[4] << 7) | (v[5] << 2) | (v[6] >> 3));
      out.push((v[6] << 5) | v[7]);
    } else if (v.length === 7) {
      out.push((v[0] << 3) | (v[1] >> 2));
      out.push((v[1] << 6) | (v[2] << 1) | (v[3] >> 4));
      out.push((v[3] << 4) | (v[4] >> 1));
      out.push((v[4] << 7) | (v[5] << 2) | (v[6] >> 3));
    } else if (v.length === 5) {
      out.push((v[0] << 3) | (v[1] >> 2));
      out.push((v[1] << 6) | (v[2] << 1) | (v[3] >> 4));
      out.push((v[3] << 4) | (v[4] >> 1));
    } else if (v.length === 4) {
      out.push((v[0] << 3) | (v[1] >> 2));
      out.push((v[1] << 6) | (v[2] << 1) | (v[3] >> 4));
    } else if (v.length === 2) {
      out.push((v[0] << 3) | (v[1] >> 2));
    }
  }
  return new Uint8Array(out);
}

// Normalizes and decodes a formatted 256-bit Offline Recovery Key
// (RATCHET-RK-XXXX-... = 52 base32 chars) into its raw 32 bytes, matching Go
// vault.ParseRecoveryKey / base32.StdEncoding.WithPadding(base32.NoPadding).
function parseRecoveryKeyBase32(input) {
  let s = String(input || "").toUpperCase();
  s = s.replace(/[- \t\r\n]/g, "");
  if (s.startsWith("RATCHETRK")) s = s.slice("RATCHETRK".length);
  if (s.length !== 52) throw new Error("Invalid Offline Recovery Key length.");
  // The 52nd char carries the final real bit in its top position; its low 4 bits
  // must be zero (a 32-byte key occupies exactly 256 of the 260 bits).
  const last = BASE32_ALPHABET.indexOf(s[51]);
  if (last < 0) throw new Error("Invalid Offline Recovery Key character.");
  if ((last & 0x0f) !== 0) throw new Error("Invalid Offline Recovery Key encoding.");
  const out = base32DecodeNoPadding(s);
  if (out.byteLength !== 32) throw new Error("Invalid Offline Recovery Key encoding.");
  return out;
}

// Unwraps the 32-byte Vault private key from the Offline Recovery Key slot using
// PBKDF2-HMAC-SHA-256 + AES-256-GCM. Matches Go vault.UnwrapVaultKeyWithRecovery.
async function unwrapVaultPrivWithRecovery(user, recoveryKeyStr, saltB64, wrappedKeyB64, iter = 100000) {
  const rkBytes32 = parseRecoveryKeyBase32(recoveryKeyStr);
  const kekBase = await crypto.subtle.importKey("raw", rkBytes32, "PBKDF2", false, ["deriveKey"]);
  rkBytes32.fill(0);
  const kek = await crypto.subtle.deriveKey(
    { name: "PBKDF2", salt: b64LooseToBuf(saltB64), iterations: iter || 100000, hash: "SHA-256" },
    kekBase,
    { name: "AES-GCM", length: 256 },
    false,
    ["decrypt"]
  );
  const raw = b64LooseToBuf(wrappedKeyB64);
  const iv = raw.subarray(0, 12);
  const ct = raw.subarray(12);
  const pt = new Uint8Array(
    await crypto.subtle.decrypt(
      { name: "AES-GCM", iv, additionalData: new TextEncoder().encode("ratchet-recovery-slot-v1:" + user), tagLength: 128 },
      kek,
      ct
    )
  );
  if (pt.byteLength !== 32) throw new Error("Corrupted recovery slot.");
  return pt;
}

function makeBufferReader(buf) {
  let sent = false;
  return {
    read: async () => {
      if (sent) return { done: true, value: undefined };
      sent = true;
      return { done: false, value: buf };
    },
  };
}

// Streams plaintext from a { read() => {done, value} } reader, AES-256-GCM
// chunk-encrypting it into the RFIDO7Z v1 framing. `parts` returns the magic +
// header prefix followed by every ciphertext chunk, ready for a single Blob.
async function streamEncryptFido7z(reader, aesKey, noncePrefix, prefixAndHeader, chunkSize, onProgress) {
  const parts = [prefixAndHeader];
  const queue = [];
  let queueLen = 0;
  let chunkIndex = 0;
  let plainTotal = 0;

  async function encryptOne(data, isFinal) {
    const iv = buildNonce(noncePrefix, chunkIndex, isFinal);
    const ad = chunkIndex === 0 ? prefixAndHeader : new Uint8Array(0);
    const ct = new Uint8Array(
      await crypto.subtle.encrypt({ name: "AES-GCM", iv, additionalData: ad, tagLength: 128 }, aesKey, data)
    );
    parts.push(ct);
    chunkIndex++;
  }

  function take(n) {
    const out = new Uint8Array(Math.min(n, queueLen));
    let off = 0;
    while (off < out.byteLength) {
      const head = queue[0];
      const need = out.byteLength - off;
      if (head.byteLength <= need) {
        out.set(head, off);
        off += head.byteLength;
        queueLen -= head.byteLength;
        queue.shift();
      } else {
        out.set(head.subarray(0, need), off);
        queue[0] = head.subarray(need);
        queueLen -= need;
        off = out.byteLength;
      }
    }
    return out;
  }

  let done = false;
  while (!done) {
    const rd = await reader.read();
    if (rd.value && rd.value.byteLength) {
      queue.push(rd.value);
      queueLen += rd.value.byteLength;
    }
    done = rd.done;
    // Emit a non-final chunk only when STRICTLY more than one chunk is buffered,
    // so at least one byte is guaranteed to follow in the stream.
    while (queueLen > chunkSize) {
      const chunk = take(chunkSize);
      await encryptOne(chunk, false);
      plainTotal += chunk.byteLength;
      if (onProgress) onProgress(plainTotal);
    }
  }
  // Final chunk: whatever remains (0..chunkSize bytes), always emitted (even 0
  // bytes -> a single 16-byte GCM tag).
  const final = take(chunkSize);
  await encryptOne(final, true);
  plainTotal += final.byteLength;
  if (onProgress) onProgress(plainTotal);

  return parts;
}

async function parseFido7zHeader(file) {
  const head = new Uint8Array(await file.slice(0, 12).arrayBuffer());
  if (head.byteLength < 12) throw new Error("Not a .7z.fido archive (file too short).");
  for (let i = 0; i < 8; i++) {
    if (head[i] !== RFIDO7Z_MAGIC[i]) throw new Error("Not a .7z.fido archive (bad magic bytes).");
  }
  const headerLen = fido7zHeaderLen(head);
  if (headerLen < 1 || headerLen > 65536) throw new Error("Invalid .7z.fido header length.");
  if (12 + headerLen + 16 > file.size) throw new Error("Corrupted or truncated .7z.fido archive.");
  const prefixAndHeader = new Uint8Array(await file.slice(0, 12 + headerLen).arrayBuffer());
  let header;
  try {
    header = JSON.parse(new TextDecoder().decode(prefixAndHeader.subarray(12)));
  } catch {
    throw new Error("Invalid .7z.fido header JSON.");
  }
  if (header.v !== 1) throw new Error("Unsupported .7z.fido archive version.");
  if (header.kdf !== "hkdf-sha256") throw new Error("Unsupported .7z.fido key derivation.");
  if (header.aead !== "aes-256-gcm-chunked") throw new Error("Unsupported .7z.fido encryption scheme.");
  if (!(header.chunk_size >= 1024 && header.chunk_size <= 16777216)) throw new Error("Invalid .7z.fido chunk size.");
  if (!header.rp_id || !header.credential_id || !header.prf_salt || !header.hkdf_salt || !header.nonce_prefix) {
    throw new Error("Incomplete .7z.fido header metadata.");
  }
  if (b64UrlToBuf(header.nonce_prefix).byteLength !== 7) {
    throw new Error("Invalid .7z.fido nonce prefix length.");
  }
  return { header, headerLen, prefixAndHeader };
}

function sanitizeArchiveDomain(host) {
  const h = String(host || "localhost")
    .trim()
    .toLowerCase()
    .replace(/^\[|\]$/g, "")
    .replace(/[^a-z0-9._-]+/g, "-")
    .replace(/^[-.]+|[-.]+$/g, "");
  return h || "localhost";
}

function localISODate(d = new Date()) {
  const y = d.getFullYear();
  const m = String(d.getMonth() + 1).padStart(2, "0");
  const day = String(d.getDate()).padStart(2, "0");
  return `${y}-${m}-${day}`;
}

function workspaceArchiveBaseName(pod, domainHint) {
  const domain = sanitizeArchiveDomain(window.location.hostname || domainHint || "localhost");
  const slug = (pod && pod.slug) || "pod";
  return `${domain}-${slug}-${localISODate()}.7z`;
}

function sanitizeFido7zFilename(name) {
  let base = String(name || "workspace.7z")
    .replace(/^.*[\\/]/, "")
    .replace(/[\x00-\x1f\x7f]/g, "")
    .trim();
  if (!base) base = "workspace.7z";
  if (!/\.7z$/i.test(base)) base += ".7z";
  return base;
}

function fido7zDomainMismatch(rpId) {
  const host = window.location.hostname;
  if (!rpId) return false;
  if (rpId === host) return false;
  if (host.length > rpId.length && host.endsWith("." + rpId)) return false;
  return true;
}

// 7-Zip archives start with the 6-byte signature "7z\xBC\xAF\x27\x1C".
function has7zMagic(u8) {
  return Boolean(
    u8 &&
      u8.byteLength >= 6 &&
      u8[0] === 0x37 &&
      u8[1] === 0x7a &&
      u8[2] === 0xbc &&
      u8[3] === 0xaf &&
      u8[4] === 0x27 &&
      u8[5] === 0x1c
  );
}

// ".7z.fido" encrypted archives start with the 8-byte "RFIDO7Z\x01" signature.
function isRfido7zMagic(u8) {
  if (!u8 || u8.byteLength < 8) return false;
  for (let i = 0; i < 8; i++) {
    if (u8[i] !== RFIDO7Z_MAGIC[i]) return false;
  }
  return true;
}

// Suggest a Pod name from a backup archive filename, e.g.
// "ratchet.example.com-infra-ops-2026-12-11.7z.fido" -> "infra-ops".
function suggestPodNameFromArchive(filename) {
  let stem = String(filename || "").replace(/^.*[\\/]/, "");
  stem = stem.replace(/\.fido$/i, "").replace(/\.7z$/i, "");
  stem = stem.replace(/-\d{4}-\d{2}-\d{2}$/, "");
  const domain = sanitizeArchiveDomain(window.location.hostname);
  const prefix = `${domain}-`;
  if (stem.length > prefix.length && stem.toLowerCase().startsWith(prefix.toLowerCase())) {
    stem = stem.slice(prefix.length);
  }
  return stem.trim();
}

async function exportWorkspace(pod) {
  if (!pod) return;
  if (pod.encrypted) {
    if (isPodLocked(pod)) {
      toast("Unlock this encrypted Pod before exporting its workspace");
      openUnlockPodModal(pod.id);
      return;
    }
    openExportEncryptedWorkspaceModal(pod);
    return;
  }
  downloadWorkspacePlain(pod);
}

async function downloadWorkspacePlain(pod) {
  const filename = workspaceArchiveBaseName(pod);
  toast(`Preparing ${filename}…`);
  try {
    const resp = await fetch(`/api/pods/${encodeURIComponent(pod.id)}/workspace/export`, { credentials: "same-origin" });
    if (!resp.ok) {
      let msg = `${resp.status} ${resp.statusText}`;
      try {
        const j = await resp.json();
        if (j && typeof j === "object" && (j.error || j.message)) msg = j.error || j.message;
      } catch {
        /* not JSON */
      }
      toast(msg, "error");
      return;
    }
    const blob = await resp.blob();
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.download = filename;
    a.click();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
    toast("Pod backup exported (.7z)", "ok");
  } catch (e) {
    toast(e.message || String(e), "error");
  }
}

async function openExportEncryptedWorkspaceModal(pod) {
  if (!pod) return;
  // Fetch the archive keyring up-front (falling back to /api/security/status)
  // so navigator.credentials.get stays fully synchronous inside the button click
  // gesture below — no fetch/await between click and the WebAuthn prompt.
  let keyring = null;
  let sec = null;
  try {
    keyring = await api("/api/security/archive-keyring");
  } catch {
    keyring = null;
  }
  if (!keyring) {
    try {
      sec = await api("/api/security/status");
    } catch (e) {
      toast(e.message || String(e), "error");
      return;
    }
  }
  const keys =
    keyring && Array.isArray(keyring.credentials) && keyring.credentials.length
      ? keyring.credentials
      : (sec && sec.webauthn) || [];
  if (!keys.length) {
    toast("Register a WebAuthn PRF security key before exporting an encrypted archive", "error");
    openSecurityModal();
    return;
  }
  const rpId = (keyring && keyring.rp_id) || (sec && sec.rp_id) || window.location.hostname;
  const allowCredentials = keys.map((c) => {
    const cred = { type: "public-key", id: b64UrlToBuf(c.credential_id) };
    if (Array.isArray(c.transports) && c.transports.length) cred.transports = c.transports;
    return cred;
  });
  const uvPolicy = fido7zUvPolicy(keys);
  const previewBaseName = workspaceArchiveBaseName(pod, rpId);
  const vaultReady = Boolean(keyring && keyring.vault_initialized && keyring.public_key_b64);

  const intro = vaultReady
    ? `Encrypt the backup of <b>${esc(previewBaseName)}</b> in your browser using WebAuthn PRF. The resulting <b>.7z.fido</b> Pod backup contains <code>/workspace</code> files, every active &amp; archived bot, their full configuration, and all chat histories. It can be decrypted with any of your enrolled FIDO2 security keys (including backup keys added later) or your Offline Recovery Key.`
    : `Encrypt the backup of <b>${esc(previewBaseName)}</b> in your browser using WebAuthn PRF (<code>hmac-secret</code>). The resulting <b>.7z.fido</b> Pod backup contains <code>/workspace</code> files, every active &amp; archived bot, their full configuration, and all chat histories, and is bound to the single FIDO2 key you touch now.`;

  const body = `
    <div class="muted small" style="margin-bottom:14px">
      ${intro}
    </div>
    <div class="fido-meta-grid">
      <div><span class="k">Pod</span><span class="v">${esc(pod.display_name || pod.slug)}</span></div>
      <div><span class="k">Archive</span><span class="v mono">${esc(previewBaseName)}.fido</span></div>
      <div><span class="k">RP ID</span><span class="v mono">${esc(rpId)}</span></div>
      <div><span class="k">Security Keys</span><span class="v">${keys.length} enrolled</span></div>
    </div>
    <div class="unlock-touch-card" style="margin-top:14px">
      <div class="unlock-touch-icon">🔑</div>
      <div id="fido7z-export-status" class="unlock-touch-status">Click below and touch your security key to encrypt &amp; download.</div>
      <div id="fido7z-export-progress" class="fido-progress indeterminate" hidden><div class="fido-progress-bar"></div></div>
      <div style="display:flex; gap:8px; justify-content:center; margin-top:12px; flex-wrap:wrap">
        <button type="button" class="btn primary" id="fido7z-export-touch">🔑 Touch Security Key &amp; Export</button>
      </div>
    </div>`;

  openModal("🔒 Export Pod Archive (.7z.fido)", body, {
    onMount: (root) => {
      const btn = root.querySelector("#fido7z-export-touch");
      const statusEl = root.querySelector("#fido7z-export-status");
      const progressEl = root.querySelector("#fido7z-export-progress");
      if (btn) {
        btn.addEventListener("click", () => {
          void startFido7zExportTouch(pod, { keyring, sec, keys, rpId, allowCredentials, uvPolicy, statusEl, progressEl, btn });
        });
      }
    },
  });
}

async function startFido7zExportTouch(pod, ctx) {
  const { keyring, sec, keys, rpId, allowCredentials, uvPolicy, statusEl, progressEl, btn } = ctx;
  const setStatus = (msg) => {
    if (statusEl) statusEl.textContent = msg;
  };
  if (btn) btn.disabled = true;
  if (progressEl) progressEl.hidden = false;
  try {
    // Random material is generated synchronously inside the click gesture; no
    // await (and no fetch) occurs before navigator.credentials.get below, so the
    // transient user activation survives Firefox/Safari's prompt requirements.
    const prfSaltBytes = new Uint8Array(32);
    const hkdfSaltBytes = new Uint8Array(32);
    const noncePrefixBytes = new Uint8Array(7);
    const challenge = new Uint8Array(32);
    crypto.getRandomValues(prfSaltBytes);
    crypto.getRandomValues(hkdfSaltBytes);
    crypto.getRandomValues(noncePrefixBytes);
    crypto.getRandomValues(challenge);

    setStatus("Touch your blinking security key…");
    const assertion = await navigator.credentials.get({
      publicKey: {
        challenge,
        rpId,
        timeout: 120000,
        userVerification: uvPolicy,
        allowCredentials,
        extensions: { prf: { eval: { first: prfSaltBytes } } },
      },
    });
    if (!assertion) throw new Error("Security key touch was cancelled.");
    const prf = extractPRFOutput(assertion);
    if (!prf.output) {
      throw new Error("Your security key did not return a WebAuthn PRF secret. Use a FIDO2 hardware key with hmac-secret / PRF support.");
    }
    const credIdB64Url = bufToB64Url(assertion.rawId);
    const authData = new Uint8Array(assertion.response.authenticatorData);
    const uvPerformed = authData.length > 32 ? (authData[32] & 0x04) !== 0 : false;

    let transportsArr = [];
    const keyList = (keys && keys.length ? keys : (sec && sec.webauthn) || []);
    const matched = keyList.find((c) => c.credential_id === credIdB64Url);
    if (matched && Array.isArray(matched.transports)) transportsArr = matched.transports;

    const baseFilename = workspaceArchiveBaseName(pod, rpId);
    const header = {
      v: 1,
      kdf: "hkdf-sha256",
      aead: "aes-256-gcm-chunked",
      chunk_size: FIDO7Z_CHUNK_SIZE,
      rp_id: rpId,
      credential_id: credIdB64Url,
      transports: transportsArr,
      user_verification: uvPolicy,
      uv: uvPerformed,
      prf_salt: bufToB64Url(prfSaltBytes),
      hkdf_salt: bufToB64Url(hkdfSaltBytes),
      nonce_prefix: bufToB64Url(noncePrefixBytes),
      filename: baseFilename,
      created_at: new Date().toISOString(),
    };

    // Derive the raw 32-byte archive key, import it as the chunk-cipher AES key,
    // and (when the Vault keyring is initialized) ECIES-seal it to the Vault
    // public key so ANY enrolled FIDO2 key or the Offline Recovery Key can later
    // decrypt the archive. The header must be serialized AFTER vault_envelope is
    // attached because the whole header prefix is AAD for chunk 0.
    const prfBytes = b64UrlToBuf(prf.output);
    const archiveKeyBytes = await deriveFido7zArchiveKeyBytes(prfBytes, header);
    const aesKey = await importAesGcmKey(archiveKeyBytes, "encrypt");

    if (keyring && keyring.vault_initialized && keyring.public_key_b64) {
      const sealedKeyB64 = await sealFido7zArchiveKeyToVaultPub(keyring.public_key_b64, rpId, archiveKeyBytes);
      header.vault_envelope = {
        user: keyring.user,
        public_key_b64: keyring.public_key_b64,
        prf_salt_b64: keyring.prf_salt_b64,
        sealed_key_b64: sealedKeyB64,
        recovery_salt_b64: keyring.recovery_salt_b64 || "",
        recovery_wrapped_key: keyring.recovery_wrapped_key || "",
        pbkdf2_iter: keyring.pbkdf2_iter || 100000,
        credentials: (keyring.credentials || []).map((c) => ({
          credential_id: c.credential_id,
          name: c.name || "",
          prf_salt_b64: c.prf_salt_b64 || keyring.prf_salt_b64,
          wrapped_key: c.wrapped_key,
          user_verification: c.user_verification || "preferred",
          transports: c.transports || [],
        })),
      };
    }
    archiveKeyBytes.fill(0);

    const headerBytes = new TextEncoder().encode(JSON.stringify(header));
    if (headerBytes.byteLength < 1 || headerBytes.byteLength > 65536) throw new Error("Archive header is too large.");
    const prefixAndHeader = new Uint8Array(12 + headerBytes.byteLength);
    prefixAndHeader.set(RFIDO7Z_MAGIC, 0);
    prefixAndHeader[8] = (headerBytes.byteLength >>> 24) & 0xff;
    prefixAndHeader[9] = (headerBytes.byteLength >>> 16) & 0xff;
    prefixAndHeader[10] = (headerBytes.byteLength >>> 8) & 0xff;
    prefixAndHeader[11] = headerBytes.byteLength & 0xff;
    prefixAndHeader.set(headerBytes, 12);

    setStatus("Compressing & encrypting… 0.0 MB");
    const resp = await fetch(`/api/pods/${encodeURIComponent(pod.id)}/workspace/export`, { credentials: "same-origin" });
    if (!resp.ok) {
      let msg = `${resp.status} ${resp.statusText}`;
      try {
        const j = await resp.json();
        if (j && typeof j === "object" && (j.error || j.message)) msg = j.error || j.message;
      } catch {
        /* not JSON */
      }
      throw new Error(msg);
    }

    const reader = resp.body ? resp.body.getReader() : makeBufferReader(new Uint8Array(await resp.arrayBuffer()));
    const parts = await streamEncryptFido7z(reader, aesKey, noncePrefixBytes, prefixAndHeader, FIDO7Z_CHUNK_SIZE, (plainBytes) => {
      setStatus(`Compressing & encrypting… ${(plainBytes / 1048576).toFixed(1)} MB`);
    });

    const blob = new Blob(parts, { type: "application/octet-stream" });
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.download = `${baseFilename}.fido`;
    a.click();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
    toast("Encrypted workspace exported", "ok");
    closeModal();
  } catch (e) {
    const msg =
      e && e.name === "NotAllowedError"
        ? "Browser blocked the security key prompt — click again and touch your key promptly."
        : e.message || String(e);
    setStatus(msg);
    toast(msg, "error");
  } finally {
    if (btn) btn.disabled = false;
    if (progressEl) progressEl.hidden = true;
  }
}

async function openDecryptFidoArchiveModal(initialFile) {
  // Best-effort keyring fetch so offline/logged-out usage still works; the
  // keyring lets us merge in after-the-fact backup keys and the current
  // (possibly rotated) Offline Recovery Key slot.
  let keyring = null;
  try {
    keyring = await api("/api/security/archive-keyring");
  } catch {
    keyring = null;
  }

  const body = `
    <div class="muted small" style="margin-bottom:14px">
      Decrypt a <b>.7z.fido</b> encrypted workspace archive locally in your browser using any enrolled FIDO2 security key or your Offline Recovery Key (<code>RATCHET-RK-…</code>).
    </div>
    <div id="fido7z-dropzone" class="fido-dropzone" tabindex="0" role="button" aria-label="Choose a .7z.fido archive">
      <input type="file" id="fido7z-file-input" accept=".fido,.7z.fido,application/octet-stream" hidden>
      <div class="fido-dropzone-icon">🔓</div>
      <div class="fido-dropzone-title">Drop a <b>.7z.fido</b> archive here</div>
      <div class="small muted">or click to browse</div>
    </div>
    <div id="fido7z-meta"></div>
    <div id="fido7z-actions" style="display:none; margin-top:14px">
      <button type="button" class="btn primary" id="fido7z-decrypt-btn">🔑 Touch Security Key &amp; Decrypt .7z</button>
      <div id="fido7z-recovery-opt" class="fido-recovery-opt" style="display:none">
        <button type="button" class="btn ghost small" id="fido7z-recovery-toggle">🔓 Use Offline Recovery Key</button>
        <div id="fido7z-recovery-panel" class="fido-recovery-panel" hidden>
          <input type="password" id="fido7z-recovery-input" class="mono" autocomplete="off" spellcheck="false" placeholder="RATCHET-RK-XXXX-XXXX-…">
          <button type="button" class="btn primary" id="fido7z-recovery-btn">🔓 Decrypt with Recovery Key</button>
        </div>
      </div>
      <div class="fido-progress"><div class="fido-progress-bar" id="fido7z-decrypt-bar"></div></div>
      <div id="fido7z-decrypt-status" class="small muted" style="margin-top:8px"></div>
    </div>`;

  openModal("🔓 Decrypt .7z.fido Archive", body, {
    onMount: (root) => {
      const dz = root.querySelector("#fido7z-dropzone");
      const input = root.querySelector("#fido7z-file-input");
      const meta = root.querySelector("#fido7z-meta");
      const actions = root.querySelector("#fido7z-actions");
      const btn = root.querySelector("#fido7z-decrypt-btn");
      const statusEl = root.querySelector("#fido7z-decrypt-status");
      const bar = root.querySelector("#fido7z-decrypt-bar");
      const recoveryOpt = root.querySelector("#fido7z-recovery-opt");
      const recoveryToggle = root.querySelector("#fido7z-recovery-toggle");
      const recoveryPanel = root.querySelector("#fido7z-recovery-panel");
      const recoveryInput = root.querySelector("#fido7z-recovery-input");
      const recoveryBtn = root.querySelector("#fido7z-recovery-btn");
      let currentFile = initialFile || null;
      let currentParsed = null; // { header, headerLen, prefixAndHeader } cached at selection time

      async function selectFile(file) {
        currentFile = file;
        try {
          currentParsed = await parseFido7zHeader(file);
          meta.innerHTML = renderFido7zMetaCard(file, currentParsed.header, keyring);
          const env = currentParsed.header.vault_envelope;
          const hasVaultEnv = Boolean(env && env.sealed_key_b64 && env.public_key_b64);
          const hasRecovery = hasVaultEnv && Boolean(env.recovery_wrapped_key || (keyring && keyring.recovery_wrapped_key));
          if (recoveryOpt) recoveryOpt.style.display = hasRecovery ? "" : "none";
          if (recoveryPanel) recoveryPanel.hidden = true;
          if (recoveryInput) recoveryInput.value = "";
          actions.style.display = "";
        } catch (err) {
          currentFile = null;
          currentParsed = null;
          meta.innerHTML = `<div class="fido-meta-error">${esc(err.message)}</div>`;
          if (recoveryOpt) recoveryOpt.style.display = "none";
          actions.style.display = "none";
        }
      }

      dz.addEventListener("click", () => input.click());
      dz.addEventListener("keydown", (e) => {
        if (e.key === "Enter" || e.key === " ") {
          e.preventDefault();
          input.click();
        }
      });
      input.addEventListener("change", () => {
        if (input.files && input.files[0]) void selectFile(input.files[0]);
      });
      dz.addEventListener("dragover", (e) => {
        e.preventDefault();
        dz.classList.add("dragover");
      });
      dz.addEventListener("dragleave", () => dz.classList.remove("dragover"));
      dz.addEventListener("drop", (e) => {
        e.preventDefault();
        dz.classList.remove("dragover");
        if (e.dataTransfer && e.dataTransfer.files && e.dataTransfer.files[0]) void selectFile(e.dataTransfer.files[0]);
      });

      if (recoveryToggle) {
        recoveryToggle.addEventListener("click", () => {
          if (recoveryPanel) recoveryPanel.hidden = !recoveryPanel.hidden;
          if (recoveryInput && recoveryPanel && !recoveryPanel.hidden) recoveryInput.focus();
        });
      }
      const runRecoveryDecrypt = () => {
        if (!currentFile || !currentParsed) return;
        void decryptFido7zWithRecoveryKey(currentFile, currentParsed, {
          statusEl,
          btn: recoveryBtn,
          bar,
          keyring,
          recoveryKey: recoveryInput ? recoveryInput.value : "",
        });
      };
      if (recoveryBtn) recoveryBtn.addEventListener("click", runRecoveryDecrypt);
      if (recoveryInput) {
        recoveryInput.addEventListener("keydown", (e) => {
          if (e.key === "Enter") {
            e.preventDefault();
            runRecoveryDecrypt();
          }
        });
      }

      btn.addEventListener("click", () => {
        if (!currentFile || !currentParsed) return;
        void decryptFido7zFile(currentFile, currentParsed, { statusEl, btn, bar, keyring });
      });

      if (currentFile) void selectFile(currentFile);
    },
  });
}

function renderFido7zMetaCard(file, header, keyring) {
  const hasVaultEnv = Boolean(header.vault_envelope && header.vault_envelope.sealed_key_b64 && header.vault_envelope.public_key_b64);
  const mismatch = fido7zDomainMismatch(header.rp_id);
  const shortCred = header.credential_id ? `${header.credential_id.slice(0, 10)}…` : "—";
  const uvLabel = header.uv ? "PIN / Biometric required" : "Hardware touch";

  let unlockSummary;
  if (hasVaultEnv) {
    // Merge header-stored credentials with the current keyring when the Vault
    // public key matches, so after-the-fact backup keys and PIN-migrated slots
    // are counted and usable.
    const credMap = new Map();
    for (const c of header.vault_envelope.credentials || []) {
      if (c && c.credential_id) credMap.set(c.credential_id, c);
    }
    if (keyring && keyring.public_key_b64 === header.vault_envelope.public_key_b64) {
      for (const c of keyring.credentials || []) {
        if (c && c.credential_id) credMap.set(c.credential_id, c);
      }
    }
    const n = credMap.size;
    unlockSummary = `Any enrolled FIDO2 key (${n} key${n === 1 ? "" : "s"}) or Offline Recovery Key`;
  } else {
    const keys = (keyring && keyring.credentials) || [];
    const matched = keys.find((k) => k.credential_id === header.credential_id);
    const keyName = matched ? matched.name : "Not enrolled on this account";
    unlockSummary = `Single FIDO2 key (legacy v1) · ${keyName}`;
  }

  let warn = "";
  if (mismatch && hasVaultEnv) {
    warn = `
      <div class="fido-domain-warn">
        <div style="font-weight:600">⚠ RP ID mismatch</div>
        <div class="small">Hardware-key WebAuthn requires RP ID <code>${esc(header.rp_id)}</code>. You can still decrypt right here on any domain using your <b>Offline Recovery Key</b> below, or offline via:</div>
        <div class="fido-cli">./scripts/decrypt-fido-archive.py &lt;file&gt;.7z.fido</div>
      </div>`;
  } else if (mismatch) {
    warn = `
      <div class="fido-domain-warn">
        <div style="font-weight:600">⚠ RP ID mismatch</div>
        <div class="small">This archive was created for RP ID <code>${esc(header.rp_id)}</code>, which browsers will not serve from <code>${esc(window.location.hostname)}</code>. Decrypt it offline with:</div>
        <div class="fido-cli">./scripts/decrypt-fido-archive.py &lt;file&gt;.7z.fido</div>
      </div>`;
  }

  return `
    <div class="vault-card" style="margin-top:14px">
      <div style="font-weight:600; margin-bottom:10px">Archive Metadata</div>
      <div class="fido-meta-grid">
        <div><span class="k">Archive</span><span class="v">${esc(header.filename || "workspace.7z")} <span class="muted">(${fmtBytes(file.size)})</span></span></div>
        <div><span class="k">Created</span><span class="v">${esc(fmtDate(header.created_at))}</span></div>
        <div><span class="k">Unlock</span><span class="v">${esc(unlockSummary)}</span></div>
        <div><span class="k">RP ID</span><span class="v mono">${esc(header.rp_id)}</span></div>
        <div><span class="k">Verification</span><span class="v">${esc(uvLabel)}</span></div>
        <div><span class="k">Credential</span><span class="v mono">${esc(shortCred)}</span></div>
      </div>
      ${warn}
    </div>`;
}

// Shared chunk-decryption loop for both hardware-key and Offline Recovery Key
// decryption paths. Returns the decrypted plaintext `.7z` archive as an
// in-memory Blob (and its filename) WITHOUT downloading or closing any modal.
async function decryptFido7zChunksToBlob(file, parsed, aesKey, opts = {}) {
  const { statusEl, bar, errorHint } = opts;
  const setStatus = (msg) => {
    if (statusEl) statusEl.textContent = msg;
  };
  const setProgress = (pct) => {
    if (bar) bar.style.width = `${Math.max(0, Math.min(100, pct))}%`;
  };
  const { header, headerLen, prefixAndHeader } = parsed;
  const noncePrefix = b64UrlToBuf(header.nonce_prefix);
  const chunkSize = header.chunk_size;
  const plainParts = [];
  const startOffset = 12 + headerLen;
  const totalCipher = file.size - startOffset;
  let offset = startOffset;
  let chunkIndex = 0;
  let rem = file.size - offset;
  let plainTotal = 0;

  setProgress(0);
  setStatus("Decrypting… 0 B");
  while (rem > 0) {
    let take;
    let isFinal;
    if (rem > chunkSize + 16) {
      take = chunkSize + 16;
      isFinal = false;
    } else if (rem >= 16) {
      take = rem;
      isFinal = true;
    } else {
      throw new Error("Corrupted or truncated .7z.fido archive.");
    }
    const encSlice = new Uint8Array(await file.slice(offset, offset + take).arrayBuffer());
    const iv = buildNonce(noncePrefix, chunkIndex, isFinal);
    const ad = chunkIndex === 0 ? prefixAndHeader : new Uint8Array(0);
    let pt;
    try {
      pt = await crypto.subtle.decrypt({ name: "AES-GCM", iv, additionalData: ad, tagLength: 128 }, aesKey, encSlice);
    } catch (err) {
      throw new Error(errorHint || "Decryption failed — make sure you used the correct FIDO2 security key or Offline Recovery Key.");
    }
    plainParts.push(new Uint8Array(pt));
    plainTotal += pt.byteLength;
    offset += take;
    rem -= take;
    chunkIndex++;
    if (totalCipher > 0) setProgress(((offset - startOffset) / totalCipher) * 100);
    setStatus(`Decrypting… ${fmtBytes(plainTotal)}`);
  }

  const filename = sanitizeFido7zFilename(header.filename || file.name.replace(/\.fido$/i, "") || "workspace.7z");
  const blob = new Blob(plainParts, { type: "application/x-7z-compressed" });
  return { blob, filename };
}

// Decrypts all chunks then triggers the browser download (standalone "Decrypt
// .7z.fido" modal path).
async function decryptFido7zChunksAndDownload(file, parsed, aesKey, opts) {
  const { blob, filename } = await decryptFido7zChunksToBlob(file, parsed, aesKey, opts);
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = filename;
  a.click();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
  toast("Workspace archive decrypted (.7z)", "ok");
  closeModal();
}

async function decryptFido7zFile(file, parsed, opts = {}) {
  const { statusEl, btn, bar, keyring } = opts;
  const setStatus = (msg) => {
    if (statusEl) statusEl.textContent = msg;
  };
  if (btn) btn.disabled = true;
  try {
    // Header was parsed at file-selection time so nothing awaits before the
    // security-key gesture below.
    const { header } = parsed;
    const hasVaultEnv = Boolean(
      header.vault_envelope && header.vault_envelope.sealed_key_b64 && header.vault_envelope.public_key_b64
    );

    const challenge = new Uint8Array(32);
    crypto.getRandomValues(challenge);

    let allowCredentials;
    let uvPolicy;
    let prfSaltBuf;
    let credMap = null;

    if (hasVaultEnv) {
      credMap = new Map();
      for (const c of header.vault_envelope.credentials || []) {
        if (c && c.credential_id) credMap.set(c.credential_id, c);
      }
      if (keyring && keyring.public_key_b64 === header.vault_envelope.public_key_b64) {
        for (const c of keyring.credentials || []) {
          if (c && c.credential_id) credMap.set(c.credential_id, c);
        }
      }
      const creds = [...credMap.values()];
      allowCredentials = creds.map((c) => {
        const cred = { type: "public-key", id: b64UrlToBuf(c.credential_id) };
        if (Array.isArray(c.transports) && c.transports.length) cred.transports = c.transports;
        return cred;
      });
      uvPolicy = fido7zUvPolicy(creds);
      prfSaltBuf = b64LooseToBuf(header.vault_envelope.prf_salt_b64);
    } else {
      const allowCred = { type: "public-key", id: b64UrlToBuf(header.credential_id) };
      if (Array.isArray(header.transports) && header.transports.length) allowCred.transports = header.transports;
      allowCredentials = [allowCred];
      uvPolicy = header.uv ? "required" : header.user_verification || "preferred";
      prfSaltBuf = b64UrlToBuf(header.prf_salt);
    }

    // IMPORTANT: no await between here and navigator.credentials.get so the
    // transient user activation survives the browser's WebAuthn prompt.
    setStatus(hasVaultEnv ? "Touch any enrolled FIDO2 security key…" : "Touch the FIDO2 security key used to encrypt this archive…");
    const assertion = await navigator.credentials.get({
      publicKey: {
        challenge,
        rpId: header.rp_id,
        timeout: 120000,
        userVerification: uvPolicy,
        allowCredentials,
        extensions: { prf: { eval: { first: prfSaltBuf } } },
      },
    });
    if (!assertion) throw new Error("Security key touch was cancelled.");
    const prf = extractPRFOutput(assertion);
    if (!prf.output) {
      throw new Error("Your security key did not return a WebAuthn PRF secret. Use a FIDO2 hardware key with hmac-secret / PRF support.");
    }

    let aesKey;
    if (hasVaultEnv) {
      const touchedCredId = bufToB64Url(assertion.rawId);
      const slot = credMap.get(touchedCredId);
      if (!slot || !slot.wrapped_key) {
        throw new Error("This security key is not enrolled to decrypt this archive.");
      }
      const prfBytes = b64UrlToBuf(prf.output);
      const vaultPriv = await unwrapVaultPrivWithPRF(header.vault_envelope.user, touchedCredId, prfBytes, slot.wrapped_key);
      prfBytes.fill(0);
      const archiveKeyBytes = await unsealFido7zArchiveKeyWithVaultPriv(
        vaultPriv,
        header.vault_envelope.public_key_b64,
        header.rp_id,
        header.vault_envelope.sealed_key_b64
      );
      vaultPriv.fill(0);
      aesKey = await importAesGcmKey(archiveKeyBytes, "decrypt");
      archiveKeyBytes.fill(0);
    } else {
      const prfBytes = b64UrlToBuf(prf.output);
      aesKey = await deriveFido7zKey(prfBytes, header, "decrypt");
    }

    const chunkOpts = {
      statusEl,
      bar,
      errorHint: hasVaultEnv
        ? "Decryption failed — make sure you touched an enrolled FIDO2 security key."
        : "Decryption failed — make sure you touched the exact FIDO2 security key used to encrypt this archive.",
    };
    if (opts.download === false) {
      return await decryptFido7zChunksToBlob(file, parsed, aesKey, chunkOpts);
    }
    await decryptFido7zChunksAndDownload(file, parsed, aesKey, chunkOpts);
  } catch (e) {
    const msg =
      e && e.name === "NotAllowedError"
        ? "Browser blocked the security key prompt — click again and touch your key promptly."
        : e.message || String(e);
    setStatus(msg);
    if (opts.rethrow) throw new Error(msg);
    toast(msg, "error");
  } finally {
    if (btn) btn.disabled = false;
  }
}

async function decryptFido7zWithRecoveryKey(file, parsed, opts = {}) {
  const { statusEl, btn, bar, keyring, recoveryKey } = opts;
  const setStatus = (msg) => {
    if (statusEl) statusEl.textContent = msg;
  };
  if (btn) btn.disabled = true;
  try {
    const { header } = parsed;
    const env = header.vault_envelope;
    if (!env || !env.sealed_key_b64 || !env.public_key_b64) {
      throw new Error("This archive has no Offline Recovery Key slot (legacy single-key archive).");
    }
    const rk = String(recoveryKey || "").trim();
    if (!rk) throw new Error("Enter your Offline Recovery Key.");

    setStatus("Decrypting with Offline Recovery Key…");
    // Try the archive's stored recovery slot first, then (when the Vault public
    // key still matches) the keyring's current slot — this supports a recovery
    // key that was rotated after the archive was created.
    const user = env.user || (keyring && keyring.user) || "";
    const attempts = [];
    if (env.recovery_wrapped_key && env.recovery_salt_b64) {
      attempts.push({ salt: env.recovery_salt_b64, wrapped: env.recovery_wrapped_key, iter: env.pbkdf2_iter });
    }
    if (keyring && keyring.public_key_b64 === env.public_key_b64 && keyring.recovery_wrapped_key) {
      attempts.push({ salt: keyring.recovery_salt_b64, wrapped: keyring.recovery_wrapped_key, iter: keyring.pbkdf2_iter });
    }
    if (!attempts.length) throw new Error("No Offline Recovery Key slot is available for this archive.");

    let vaultPriv = null;
    for (const a of attempts) {
      try {
        vaultPriv = await unwrapVaultPrivWithRecovery(user, rk, a.salt, a.wrapped, a.iter);
        break;
      } catch {
        /* try the next slot */
      }
    }
    if (!vaultPriv) throw new Error("Invalid Offline Recovery Key for this archive.");

    const archiveKeyBytes = await unsealFido7zArchiveKeyWithVaultPriv(vaultPriv, env.public_key_b64, header.rp_id, env.sealed_key_b64);
    vaultPriv.fill(0);
    const aesKey = await importAesGcmKey(archiveKeyBytes, "decrypt");
    archiveKeyBytes.fill(0);

    const chunkOpts = {
      statusEl,
      bar,
      errorHint: "Decryption failed — make sure you used the correct Offline Recovery Key.",
    };
    if (opts.download === false) {
      return await decryptFido7zChunksToBlob(file, parsed, aesKey, chunkOpts);
    }
    await decryptFido7zChunksAndDownload(file, parsed, aesKey, chunkOpts);
  } catch (e) {
    const msg =
      e && e.name === "NotAllowedError"
        ? "Browser blocked the recovery key action — try again."
        : e.message || String(e);
    setStatus(msg);
    if (opts.rethrow) throw new Error(msg);
    toast(msg, "error");
  } finally {
    if (btn) btn.disabled = false;
  }
}

// ---------------------------------------------------------------------------
// Actions
// ---------------------------------------------------------------------------

async function refreshPods() {
  try {
    const data = await api("/api/pods");
    state.pods = Array.isArray(data) ? data : data && data.pods ? data.pods : [];
    for (const p of state.pods) {
      for (const b of p.bots || []) {
        applyBotState(b.id, b.state, b.current_activity, b.state_seq);
      }
    }
    for (const p of state.pods) {
      if (isPodLocked(p)) purgeLockedPodClientState(p.id);
    }
  } catch (e) {
    toast(e.message, "error");
    return;
  }
  if (!state.selectedBotId || !selectedBot()) {
    const activeBots = state.pods.flatMap((p) => activePodBots(p));
    // A #/bot/<id> deep link (notification tap) takes precedence over the
    // persisted selection so repeat taps always land on the intended bot. It
    // may name a task, so resolve via the unified lookup and then validate.
    const deepLinkId = deepLinkBotIdFromHash();
    const savedId = deepLinkId || storageGet("ratchet.selectedBotId");
    let savedBot = savedId ? findBot(savedId) : null;
    if (savedBot && savedBot.archived) savedBot = null;
    if (savedBot && isTaskBot(savedBot)) {
      const par = findParentBot(savedBot.id);
      if (!par || par.archived) savedBot = null;
    }
    const pick =
      savedBot ||
      activeBots.find((b) => {
        const s = botStateOf(b).state || b.state;
        return s && s !== "sleeping";
      }) ||
      activeBots[0];
    if (pick) {
      state.selectedBotId = pick.id;
      state.selectedLockedPodId = null;
    } else {
      state.selectedBotId = null;
      // A deep link that points at a bot we cannot see most likely lives inside
      // a locked encrypted Pod (whose bot roster is hidden while locked). Show
      // the Pod's unlock screen and a helpful hint instead of failing silently.
      if (deepLinkId && !savedBot) {
        const lockedPods = state.pods.filter((p) => isPodLocked(p));
        if (lockedPods.length > 0) {
          state.selectedLockedPodId = lockedPods[0].id;
          toast("That bot lives in a locked encrypted Pod — unlock it to open it", "warn");
        } else {
          toast(`Deep-linked bot not found`, "warn");
        }
      }
      if (state.pods.length > 0 && (!state.selectedLockedPodId || !state.pods.some((p) => p.id === state.selectedLockedPodId && isPodLocked(p)))) {
        state.selectedLockedPodId = state.pods[0].id;
      }
    }
    state.mountedBotId = null;
    persistSelectedBot();
  }
  reconcileUnread();
  renderSidebar();
  renderMain();
  syncAutoLockWarnings({ skipSidebarRender: true, skipBannerRender: true });
  if (state.selectedBotId) await loadThread(state.selectedBotId);
}

// ---- `?unlock=<pod_slug>` deep link -----------------------------------------
// Invoked once at initial startup (after `refreshPods`) so a locked encrypted
// Pod reached via the `ratchet ssh-proxy` browser-unlock fallback opens its
// FIDO unlock flow automatically. The query param is scrubbed so a reload does
// not re-trigger the flow.
async function handleUnlockDeepLink() {
  let raw = "";
  try {
    raw = new URLSearchParams(window.location.search).get("unlock") || "";
  } catch {
    return;
  }
  if (!raw) return;

  // Clear `?unlock=...` from the URL bar before doing anything else.
  try {
    const url = new URL(window.location.href);
    url.searchParams.delete("unlock");
    window.history.replaceState(window.history.state || null, "", url.pathname + url.search + url.hash);
  } catch {
    /* ignore malformed URLs */
  }

  const slug = raw.trim();
  const pod = state.pods.find((p) => p.slug === slug || p.id === slug);
  if (!pod) return;

  if (pod.encrypted && isPodLocked(pod)) {
    state.selectedBotId = null;
    state.selectedLockedPodId = pod.id;
    state.mountedBotId = null;
    persistSelectedBot();
    renderSidebar();
    renderMain();
    openUnlockPodModal(pod.id);
    return;
  }

  const bots = activePodBots(pod);
  if (bots.length > 0) {
    state.selectedBotId = bots[0].id;
    state.selectedLockedPodId = null;
    state.mountedBotId = null;
    persistSelectedBot();
    renderSidebar();
    renderMain();
    await loadThread(bots[0].id);
  }
}

async function loadThread(botId, opts = {}) {
  const pod = findPodForBot(botId);
  if (pod && isPodLocked(pod)) {
    // Locked encrypted Pod: never fetch (it would 423) and never keep plaintext.
    purgeLockedPodClientState(pod.id);
    if (botId === state.selectedBotId) {
      state.mountedBotId = null;
      renderMain();
    }
    return;
  }
  const thread = getThread(botId);
  if (thread.loading) return;
  thread.loading = true;
  thread.loadingOlder = Boolean(opts.older);
  if (state.selectedBotId === botId) {
    if (opts.older || !thread.loaded) {
      renderMain({ scroll: opts.older ? "keep" : "bottom" });
    } else {
      syncLatestPill();
    }
  }
  try {
    const beforeSeq = opts.older ? thread.beforeSeq : 0;
    const res = await api(`/api/bots/${botId}/messages?before_seq=${encodeURIComponent(beforeSeq)}&limit=100`);
    const msgs = res.messages || [];
    const cps = res.checkpoints || [];
    thread.pausedEvents = res.paused_events || [];
    if (opts.older) {
      thread.messages = [...msgs, ...thread.messages];
    } else {
      // Race-free merge: don't clobber messages that arrived via message_created
      // or tool_error_resolved updates from message_updated SSE while GET was in flight.
      const merged = new Map();
      for (const m of thread.messages) merged.set(m.seq, m);
      for (const m of msgs) {
        const prev = merged.get(m.seq);
        if (prev && prev.tool_error_resolved && !m.tool_error_resolved) {
          merged.set(m.seq, {
            ...m,
            tool_error_resolved: true,
            tool_error_resolution: prev.tool_error_resolution || m.tool_error_resolution || "",
          });
        } else {
          merged.set(m.seq, m);
        }
      }
      thread.messages = [...merged.values()].sort((a, b) => a.seq - b.seq);
      thread.checkpoints = [];
    }
    for (const c of cps) if (!thread.checkpoints.some((x) => x.id === c.id)) thread.checkpoints.push(c);
    thread.checkpoints.sort((a, b) => a.covered_through_seq - b.covered_through_seq);
    thread.hasMore = msgs.length >= 100;
    if (thread.messages.length) thread.beforeSeq = thread.messages[0].seq;
    thread.loaded = true;
    if (state.selectedBotId === botId && !document.hidden) markBotRead(botId);

    // Hydrate the live stream snapshot (before_seq=0 only) so a mid-turn reload
    // restores the in-flight reasoning/content buffers.
    if (!opts.older && res.live) {
      const live = res.live;
      applyBotState(botId, live.state, live.current_activity, live.seq);
      const liveSeq = Number(live.seq) || 0;
      if (live.state === "thinking" || live.content || live.reasoning) {
        const prevStream = state.streams.get(botId);
        let content = live.content || "";
        let reasoning = live.reasoning || "";
        let maxSeq = liveSeq;
        if (prevStream && Array.isArray(prevStream.pendingDeltas)) {
          for (const d of prevStream.pendingDeltas) {
            if (d.seq > liveSeq) {
              if (d.kind === "content") content += d.delta;
              else if (d.kind === "reasoning") reasoning += d.delta;
              maxSeq = Math.max(maxSeq, d.seq);
            }
          }
        }
        state.streams.set(botId, { botId, content, reasoning, seq: maxSeq, hydrated: true, pendingDeltas: [] });
      } else {
        const prevStream = state.streams.get(botId);
        if (prevStream && (!prevStream.seq || !liveSeq || liveSeq >= prevStream.seq)) {
          state.streams.delete(botId);
        }
      }
    }
  } catch (e) {
    if (e && (e.status === 423 || /locked/i.test(String(e.message || "")))) {
      if (pod) {
        pod.locked = true;
        if (pod.vm_status) {
          pod.vm_status.locked = true;
          pod.vm_status.state = "locked";
        }
        purgeLockedPodClientState(pod.id);
        renderSidebar();
        if (botId === state.selectedBotId) {
          state.mountedBotId = null;
          renderMain();
        }
        return; // normal locked state is not an error to toast
      }
    }
    toast(e.message, "error");
  } finally {
    thread.loading = false;
    thread.loadingOlder = false;
  }
  if (state.selectedBotId === botId) renderMain({ scroll: opts.older ? "keep" : "bottom" });
  renderSidebar();
}

let resumeSyncPromise = null;
function syncOnResume() {
  state.syncingOnResume = true;
  syncLatestPill();
  if (resumeSyncPromise) return resumeSyncPromise;
  resumeSyncPromise = (async () => {
    try {
      const targetBefore = state.selectedBotId;
      await refreshPods();
      if (state.selectedBotId && state.selectedBotId !== targetBefore) {
        await loadThread(state.selectedBotId);
      }
    } finally {
      resumeSyncPromise = null;
      state.syncingOnResume = false;
      syncLatestPill();
    }
  })();
  return resumeSyncPromise;
}

function captureComposerDraft() {
  const bot = selectedBot();
  const ta = $("#composer-input");
  if (bot && ta) {
    state.composerDrafts.set(bot.id, ta.value);
    persistComposerDrafts();
  }
}

// ---- Notification deep-link router (#/bot/<id>) ----------------------------
// Returns the URL-decoded bot id from a `#/bot/<bot_id>` fragment, or null when
// the fragment is absent or points elsewhere.
function deepLinkBotIdFromHash() {
  const h = (location.hash || "").slice(1); // strip the leading '#'
  if (!h.startsWith("/bot/")) return null;
  const raw = h.slice("/bot/".length);
  if (!raw) return null;
  try {
    return decodeURIComponent(raw);
  } catch {
    return raw;
  }
}

// ---- Focused-tab presence heartbeat ----------------------------------------
// Reports which bot this tab is actively viewing and whether it is visible, so
// the server can suppress duplicate push notifications for the focused view.
// Dedupes identical consecutive payloads to avoid spamming POST /api/presence.
let lastPresencePayload = "";
function sendPresence() {
  if (!state.sseClientId) return;
  const payload = {
    client_id: state.sseClientId,
    bot_id: state.selectedBotId || "",
    visible: !document.hidden,
  };
  const key = JSON.stringify(payload);
  if (key === lastPresencePayload) return;
  lastPresencePayload = key;
  void fetch("/api/presence", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: key,
  }).catch(() => {});
}

function selectBot(botId) {
  if (state.unreadCountByBot.get(botId) > 0) markBotRead(botId);
  if (state.selectedBotId === botId) return;
  if (voice.state !== "idle") finishVoice(false);
  captureComposerDraft();
  state.selectedBotId = botId;
  state.selectedLockedPodId = null;
  persistSelectedBot();
  // Keep the URL fragment in sync so notification deep links and browser
  // history reflect the active bot. replaceState never fires "hashchange", so
  // this cannot trigger a duplicate selection/reload.
  try {
    history.replaceState(null, "", "#/bot/" + encodeURIComponent(botId));
  } catch {
    /* some sandboxed/TWA contexts disallow history mutation */
  }
  markBotRead(botId);
  state.mountedBotId = null; // force a fresh mount so the composer swaps drafts
  renderSidebar();
  renderMain({ scroll: "bottom" });
  const thread = getThread(botId);
  if (!thread.loaded) loadThread(botId, { scroll: "bottom" });
  ensureSpeechHistoryLoaded(botId);
  sendPresence();
}

async function stopBot(botId) {
  cancelBotSpeech(botId);
  try {
    await api(`/api/bots/${botId}/stop`, { method: "POST" });
    toast("Stop requested", "ok");
  } catch (e) {
    toast(e.message, "error");
  }
}
async function resumeHops(botId) {
  try {
    await api(`/api/bots/${botId}/resume-hops`, { method: "POST" });
    toast("Resumed autonomous chain", "ok");
  } catch (e) {
    toast(e.message, "error");
  }
}
async function compactBot(botId) {
  const modalBtn = $("#bot-modal-compact-btn");
  if (modalBtn) {
    modalBtn.disabled = true;
    modalBtn.textContent = "Compacting…";
  }
  toast("Compacting conversation…");
  try {
    const cp = await api(`/api/bots/${botId}/compact`, { method: "POST" });
    if (cp && cp.id) toast("Conversation compacted", "ok");
    else toast("Nothing new to compact");
  } catch (e) {
    toast(e.message, "error");
  } finally {
    const btnNow = $("#bot-modal-compact-btn");
    if (btnNow) {
      const b = findBot(botId);
      const pod = b ? findPodForBot(botId) : null;
      btnNow.disabled = Boolean((pod && isPodLocked(pod)) || (b && isBotActive(b)));
      btnNow.textContent = "Compact";
    }
  }
}
async function resetVM(podId) {
  try {
    const st = await api(`/api/pods/${podId}/container/reset`, { method: "POST" });
    const pod = state.pods.find((x) => x.id === podId);
    if (pod && st) {
      pod.vm_status = st;
      renderSidebar();
    }
    if (podTop.podId === podId && st) {
      podTop.vm = st;
      renderPodTopUI();
    }
    const modalRoot = $("#modal-root");
    if (modalRoot && modalRoot.querySelector('[data-pane="vm"]')) {
      loadPodVMPane(podId, modalRoot);
    }
    toast("Pod container reset", "ok");
  } catch (e) {
    toast(e.message, "error");
  }
}
async function deleteWebhook(id) {
  if (!confirm("Delete this webhook?")) return;
  try {
    await api(`/api/webhooks/${id}`, { method: "DELETE" });
    toast("Webhook deleted", "ok");
    closeModal();
  } catch (e) {
    toast(e.message, "error");
  }
}
async function deleteSchedule(id, botId) {
  if (!confirm("Delete this schedule?")) return;
  try {
    await api(`/api/bots/${botId}/schedules/${id}`, { method: "DELETE" });
    toast("Schedule deleted", "ok");
    const b = findBot(botId);
    if (b) b.active_schedule_count = Math.max(0, (Number(b.active_schedule_count) || 0) - 1);
    renderHeader();
    const totalActive = allThreads().reduce((sum, x) => sum + (Number(x.active_schedule_count) || 0), 0);
    if (totalActive <= 0) {
      closeModal();
    } else {
      // Re-render the active-schedules modal body in place (re-fetches + resyncs counts).
      const modalRoot = $("#modal-root");
      if (modalRoot && modalRoot.querySelector(".modal-body")) {
        await openActiveSchedulesModal(botId);
      }
    }
  } catch (e) {
    toast(e.message, "error");
  }
}
async function updateSource(id) {
  try {
    await api(`/api/skills/sources/${id}/update`, { method: "POST" });
    toast("Skill source updated (pulled)", "ok");
  } catch (e) {
    toast(e.message, "error");
  }
}
async function deleteSource(id) {
  if (!confirm("Remove this skill source?")) return;
  try {
    await api(`/api/skills/sources/${id}`, { method: "DELETE" });
    toast("Skill source removed", "ok");
    closeModal();
  } catch (e) {
    toast(e.message, "error");
  }
}
async function deletePod(id) {
  const pod = state.pods.find((p) => p.id === id);
  const label = (pod && (pod.display_name || pod.slug)) || id;
  if (pod && pod.encrypted) {
    if (!confirm(`Permanently delete encrypted Pod "${label}", its bots, and its encrypted workspace volume?\n\nYou will need to touch your hardware security key to confirm.`)) {
      return;
    }
    try {
      const url = `/api/pods/${encodeURIComponent(id)}`;
      if (state.me && state.me.webauthn_count > 0) {
        try {
          toast("Touch your hardware security key to confirm deleting encrypted Pod…");
          const proof = await runWebAuthnPRFAssertion();
          await sendWebAuthnWithAutoMigrate(url, "DELETE", proof);
        } catch (err) {
          const rk = prompt(`${err.message}\n\nOr enter your Offline Recovery Key (RATCHET-RK-…) to confirm deleting "${label}":`);
          if (!rk || !rk.trim()) return;
          await api(url, { method: "DELETE", body: { method: "recovery", recovery_key: rk.trim() } });
        }
      } else {
        const rk = prompt(`Enter your Offline Recovery Key (RATCHET-RK-…) to confirm deleting encrypted Pod "${label}":`);
        if (!rk || !rk.trim()) return;
        await api(url, { method: "DELETE", body: { method: "recovery", recovery_key: rk.trim() } });
      }
      toast("Encrypted Pod deleted", "ok");
      closeModal();
      state.closedPods.delete(id);
      forgetPodUnread(pod);
      purgeSpeechHistoryForPod(id);
      persistClosedPods();
      await refreshPods();
    } catch (e) {
      toast(e.message || String(e), "error");
    }
    return;
  }

  if (!confirm(`Delete Pod "${label}", its bots, and its workspace volume?`)) return;
  try {
    await api(`/api/pods/${encodeURIComponent(id)}`, { method: "DELETE" });
    toast("Pod deleted", "ok");
    closeModal();
    state.closedPods.delete(id);
    forgetPodUnread(pod);
    purgeSpeechHistoryForPod(id);
    persistClosedPods();
    await refreshPods();
  } catch (e) {
    toast(e.message, "error");
  }
}
async function setBotArchived(botId, archived, opts = {}) {
  const bot = findBot(botId);
  if (!bot) return;
  let updated = null;
  try {
    updated = await api(`/api/bots/${encodeURIComponent(botId)}/archive`, {
      method: "POST",
      body: { archived: Boolean(archived) },
    });
  } catch (e) {
    toast(e.message, "error");
    return;
  }
  if (updated && typeof updated === "object") Object.assign(bot, updated);
  if (!updated || updated.archived === undefined) bot.archived = Boolean(archived);
  const podId = (updated && updated.pod_id) || bot.pod_id || "";
  if (archived) {
    deselectArchivedOrRemovedBot(botId, podId);
    deselectChildTaskIfParentArchived(botId, podId);
    toast("Bot archived", "ok");
  } else {
    if (!selectedBot()) selectBot(botId);
    else {
      renderSidebar();
      renderHeader();
    }
    toast("Bot restored to Active Bots", "ok");
  }
  if (opts.fromModal) {
    if (opts.returnToPodBots && podId) {
      const p = state.pods.find((x) => x.id === podId);
      if (p) openPodModal(p, { initialTab: "bots" });
      else closeModal();
    } else {
      closeModal();
    }
  } else {
    renderSidebar();
    renderHeader();
    refreshOpenPodBotsPane();
  }
}

async function deleteBot(id) {
  const bot = findBot(id);
  const label = (bot && (bot.display_name || bot.name)) || "this bot";
  if (!confirm(`Permanently delete archived bot "${label}" and its entire chat history? This cannot be undone.`)) return;
  const pod = findPodForBot(id);
  const paneWasOpen = Boolean($("#pod-bots-pane"));
  try {
    await api(`/api/bots/${encodeURIComponent(id)}`, { method: "DELETE" });
    toast("Bot deleted", "ok");
    if (pod && Array.isArray(pod.bots)) pod.bots = pod.bots.filter((b) => b.id !== id);
    if (state.selectedBotId === id) {
      state.selectedBotId = null;
      state.mountedBotId = null;
    }
    state.streams.delete(id);
    state.threads.delete(id);
    state.lastReadSeqByBot.delete(id);
    state.unreadCountByBot.delete(id);
    state.speechHistory.delete(id);
    state.lastInterruptedCaptionByBot.delete(id);
    if (state.speechHistoryModalBotId === id) closeModal();
    persistLastReadSeqByBot();
    persistUnreadCountByBot();
    syncUnreadDocumentTitle();
    cancelBotSpeech(id);
    state.lastInterruptedCaptionByBot.delete(id);
    if (state.composerDrafts.has(id)) {
      state.composerDrafts.delete(id);
      persistComposerDrafts();
    }
    if (!paneWasOpen) closeModal();
    await refreshPods();
    if (paneWasOpen) refreshOpenPodBotsPane();
  } catch (e) {
    toast(e.message, "error");
  }
}

// --- Form submission --------------------------------------------------------

function collectPod(form) {
  const fd = new FormData(form);
  const get = (k) => String(fd.get(k) || "").trim();
  const rawCPU = get("cpu_limit");
  const rawMem = get("memory_limit_mb");
  const encCb = form.querySelector('[name="encrypted"]');
  const rawHours = get("auto_lock_hours");
  const hours = rawHours === "" ? 12 : Math.max(0.0167, parseFloat(rawHours) || 12);
  const privCb = form.querySelector('[name="privileged"]');
  const out = {
    display_name: get("display_name"),
    slug: get("slug"),
    sandbox_image: get("sandbox_image"),
    idle_reap_seconds: parseInt(get("idle_reap_seconds") || "120", 10) || 120,
    cpu_limit: rawCPU === "" ? 0 : Math.max(0, parseFloat(rawCPU) || 0),
    memory_limit_mb: rawMem === "" ? 0 : Math.max(0, parseInt(rawMem, 10) || 0),
    privileged: privCb ? privCb.checked : false,
    allow_privileged_messages: form.querySelector('[name="allow_privileged"]').checked,
    allowed_privileged_pods: get("allowed_privileged_pods")
      .split(",")
      .map((s) => s.trim())
      .filter(Boolean),
  };
  const sshCb = form.querySelector('[name="ssh_enabled"]');
  if (sshCb) out.ssh_enabled = sshCb.checked;
  if (form.querySelector('[name="env"]')) {
    out.env = kvToObj(get("env"));
  }
  if (encCb) {
    out.encrypted = encCb.checked;
    if (encCb.checked) {
      out.auto_lock_seconds = Math.max(60, Math.round(hours * 3600));
    }
  } else if (form.querySelector('[name="auto_lock_hours"]')) {
    out.auto_lock_seconds = Math.max(60, Math.round(hours * 3600));
  }
  return out;
}

function collectBot(form) {
  const fd = new FormData(form);
  const get = (k) => String(fd.get(k) || "").trim();
  const head = normalizeAvatarHead(get("avatar_head"));
  const podId = form.dataset.podId || "";
  const botId = form.dataset.botId || "";
  const existing = botId ? findBot(botId) : null;
  const baseCfg = parseAvatarConfigObject(existing ? existing.avatar_config : "");
  let avatarConfig = "";
  if (head === "goldeneye") {
    for (const k of GOLDENEYE_CONFIG_KEYS) delete baseCfg[k];
    Object.assign(baseCfg, buildGoldeneyeConfigFromForm(form, podId));
    avatarConfig = JSON.stringify(baseCfg);
  } else if (head === "ratchet") {
    for (const k of RATCHET_CONFIG_KEYS) delete baseCfg[k];
    Object.assign(baseCfg, buildRatchetConfigFromForm(form));
    avatarConfig = JSON.stringify(baseCfg);
  } else if (PHOSPHOR_THEME_KEYS[head]) {
    avatarConfig = JSON.stringify(applyPhosphorThemeFromForm(baseCfg, form, head));
  } else if (existing) {
    avatarConfig = existing.avatar_config || "";
  }
  const out = {
    name: get("name"),
    display_name: get("display_name"),
    description: get("description"),
    system_prompt: get("system_prompt"),
    model: get("model"),
    vision_model: get("vision_model"),
    reasoning_effort: get("reasoning_effort"),
    temperature: parseFloat(get("temperature")),
    context_window: parseInt(get("context_window") || "32768", 10) || 32768,
    default_cwd: get("default_cwd"),
    tts_enabled: existing ? Boolean(existing.tts_enabled) : false,
    tts_voice: get("tts_voice") === "default" ? "" : get("tts_voice"),
    tts_style: get("tts_style") === "default" ? "" : get("tts_style"),
    tts_style_prompt: get("tts_style") === "prompt" ? get("tts_style_prompt") : "",
    avatar_head: head,
    avatar_config: avatarConfig,
  };
  if (form.querySelector('[name="env"]')) {
    out.env = kvToObj(get("env"));
  }
  return out;
}

// Streams a raw `.7z` archive into a freshly created Pod and extracts it.
// Uses XMLHttpRequest so upload progress can be surfaced; the server rolls back
// (deletes) the new Pod on error when ?rollback_on_error=1 is set.
function uploadWorkspaceArchive7z(podId, blob, opts = {}) {
  return new Promise((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    const url = `/api/pods/${encodeURIComponent(podId)}/workspace/import?rollback_on_error=1`;
    xhr.open("POST", url, true);
    xhr.withCredentials = true;
    xhr.setRequestHeader("Content-Type", "application/x-7z-compressed");
    xhr.upload.onprogress = (ev) => {
      if (ev.lengthComputable && opts.onUploadProgress) opts.onUploadProgress(ev.loaded, ev.total);
    };
    xhr.onload = () => {
      let json = null;
      const text = xhr.responseText || "";
      if (text) {
        try {
          json = JSON.parse(text);
        } catch {
          /* not JSON */
        }
      }
      if (xhr.status >= 200 && xhr.status <= 299) {
        resolve(json);
      } else {
        const parsedError = json && (json.error || json.message);
        reject(new Error(parsedError || xhr.statusText || `Upload failed (${xhr.status})`));
      }
    };
    xhr.onerror = () => reject(new Error("Upload failed — network error."));
    xhr.onabort = () => reject(new Error("Upload aborted."));
    xhr.send(blob);
  });
}

async function savePod(form) {
  const podId = form.dataset.podId || "";
  const body = collectPod(form);
  let created = null;
  let restoredWorkspace = false;
  try {
    if (podId) {
      const existing = state.pods.find((p) => p.id === podId);
      delete body.slug;
      if (existing) body.disabled_skills = existing.disabled_skills || [];
      await api(`/api/pods/${podId}`, { method: "PUT", body });
      toast("Pod updated", "ok");
    } else if (newPodRestore.file) {
      if (newPodRestore.submitting) return;
      newPodRestore.submitting = true;
      const statusEl = document.querySelector("#pod-restore-status");
      const bar = document.querySelector("#pod-restore-progress-bar");
      const progressWrap = document.querySelector("#pod-restore-progress-wrap");
      const errEl = document.querySelector("#pod-restore-error");
      const submitBtn = form.querySelector('button[type="submit"]');
      const setStatus = (msg) => {
        if (statusEl) statusEl.textContent = msg;
      };
      const setError = (msg) => {
        if (!errEl) return;
        if (msg) {
          errEl.textContent = msg;
          errEl.hidden = false;
        } else {
          errEl.textContent = "";
          errEl.hidden = true;
        }
      };
      try {
        if (body.encrypted && !(state.me && state.me.has_unlock_factors)) {
          throw new Error("Initialize Vault Security before creating an encrypted Pod");
        }
        if (submitBtn) submitBtn.disabled = true;
        if (progressWrap) progressWrap.hidden = false;
        if (bar) bar.style.width = "0%";
        setError("");

        // STEP 1 — prepare the plaintext `.7z` Blob BEFORE creating the Pod.
        let archiveBlob;
        if (newPodRestore.kind === "fido") {
          if (newPodRestore.useRecovery) {
            const recoveryInput = document.querySelector("#pod-restore-recovery-key");
            const result = await decryptFido7zWithRecoveryKey(newPodRestore.file, newPodRestore.parsedFido, {
              statusEl,
              bar,
              keyring: newPodRestore.keyring,
              recoveryKey: recoveryInput ? recoveryInput.value : "",
              download: false,
              rethrow: true,
            });
            archiveBlob = result.blob;
          } else {
            // NOTE: no `await` before this call so `navigator.credentials.get`
            // runs synchronously inside the user's submit gesture.
            const result = await decryptFido7zFile(newPodRestore.file, newPodRestore.parsedFido, {
              statusEl,
              bar,
              keyring: newPodRestore.keyring,
              download: false,
              rethrow: true,
            });
            archiveBlob = result.blob;
          }
          const head = new Uint8Array(await archiveBlob.slice(0, 6).arrayBuffer());
          if (!has7zMagic(head)) throw new Error("Decrypted archive is not a valid .7z file");
        } else {
          archiveBlob = newPodRestore.file;
        }

        // STEP 2 — create the Pod.
        setStatus("Creating Pod…");
        created = await api("/api/pods", { method: "POST", body });

        // STEP 3 — stream the archive in and extract it.
        setStatus("Uploading backup… 0%");
        if (bar) bar.style.width = "0%";
        await uploadWorkspaceArchive7z(created.id, archiveBlob, {
          onUploadProgress: (loaded, total) => {
            const pct = total > 0 ? Math.round((loaded / total) * 100) : 100;
            if (bar) bar.style.width = pct + "%";
            if (statusEl) {
              statusEl.textContent =
                loaded >= total
                  ? "Extracting backup into /workspace…"
                  : `Uploading backup… ${pct}% (${fmtBytes(loaded)} / ${fmtBytes(total)})`;
            }
          },
        });

        newPodRestore.file = null;
        restoredWorkspace = true;
      } catch (err) {
        setError(err.message || String(err));
        toast(err.message || String(err), "error");
      } finally {
        newPodRestore.submitting = false;
        if (submitBtn) submitBtn.disabled = false;
        updateRestoreSubmitLabel();
      }
      if (!restoredWorkspace) return; // keep the modal open so the user can retry
    } else {
      created = await api("/api/pods", { method: "POST", body });
      toast("Pod created", "ok");
    }
    closeModal();
    await refreshPods();
    if (created && created.id) {
      state.closedPods.delete(created.id);
      persistClosedPods();
      const newPod = state.pods.find((p) => p.id === created.id);
      if (newPod && newPod.bots && newPod.bots.length > 0) {
        if (state.selectedBotId !== newPod.bots[0].id) {
          selectBot(newPod.bots[0].id);
        } else {
          renderSidebar();
        }
      }
      if (restoredWorkspace) {
        syncWorkspacePane();
        toast("Pod created and workspace restored from backup", "ok");
      }
    }
  } catch (e) {
    toast(e.message, "error");
  }
}

// Builds the full PUT/POST body for the Bot Settings form, including the
// skills selection.
function collectBotBody(form) {
  const botId = form.dataset.botId || "";
  const body = collectBot(form);
  const skillSection = form.querySelector("[data-skill-section]");
  if (skillSection && skillSection.dataset.loaded === "1") {
    const disabled = [];
    $$('input[name="skill"]', form).forEach((cb) => {
      if (!cb.checked) disabled.push(cb.value);
    });
    body.disabled_skills = disabled;
  } else if (botId) {
    const ex = findBot(botId);
    body.disabled_skills = ex ? ex.disabled_skills || [] : [];
  }
  return body;
}

// ---- Bot Settings autosave --------------------------------------------------
// An existing bot's settings have no Save button: every edit is saved shortly
// after it is made. Saves are serialized, skipped when nothing changed, and
// flushed when the modal closes.

const BOT_AUTOSAVE_TYPING_MS = 900;
const BOT_AUTOSAVE_CHANGE_MS = 250;
// These fields rename the bot (and its /workspace/bots/<name> directory), so
// they are saved when the field is committed, never mid-typing.
const BOT_AUTOSAVE_COMMIT_ONLY = new Set(["name", "display_name"]);

let botAutosave = null; // { form, botId, lastJSON, timer, saving, again, savedAny }

function setBotAutosaveStatus(text, isError) {
  const el = document.querySelector("#bot-autosave-status");
  if (!el) return;
  el.textContent = text;
  el.style.color = isError ? "var(--danger, #e5484d)" : "";
}

function wireBotAutosave(form) {
  if (!form || !form.dataset.botId) return;
  const st = { form, botId: form.dataset.botId, lastJSON: JSON.stringify(collectBotBody(form)), timer: 0, saving: false, again: false, savedAny: false };
  botAutosave = st;
  const schedule = (ms) => {
    clearTimeout(st.timer);
    st.timer = setTimeout(() => void runBotAutosave(st), ms);
  };
  form.addEventListener("input", (e) => {
    const name = (e.target && e.target.name) || "";
    if (BOT_AUTOSAVE_COMMIT_ONLY.has(name)) return;
    const typing = e.target && (e.target.tagName === "TEXTAREA" || (e.target.tagName === "INPUT" && /^(text|number|search|url|)$/.test(e.target.type || "")));
    schedule(typing ? BOT_AUTOSAVE_TYPING_MS : BOT_AUTOSAVE_CHANGE_MS);
  });
  form.addEventListener("change", () => schedule(BOT_AUTOSAVE_CHANGE_MS));
  // Buttons inside the form (randomize, presets, clear, icon pills…) change
  // fields from script without firing input events.
  form.addEventListener("click", (e) => {
    if (e.target && e.target.closest("button")) schedule(BOT_AUTOSAVE_CHANGE_MS);
  });
}

async function runBotAutosave(st) {
  clearTimeout(st.timer);
  st.timer = 0;
  if (st.saving) {
    st.again = true;
    return;
  }
  // The form may already be detached (flush on close); its field values are
  // still readable.
  const body = collectBotBody(st.form);
  if (!body.name) {
    if (botAutosave === st) setBotAutosaveStatus("Name (slug) is required", true);
    return;
  }
  const json = JSON.stringify(body);
  if (json === st.lastJSON) return;
  st.saving = true;
  if (botAutosave === st) setBotAutosaveStatus("Saving…");
  try {
    const updated = await api(`/api/bots/${st.botId}`, { method: "PUT", body });
    st.lastJSON = json;
    st.savedAny = true;
    // The bot_updated event refreshes the visible UI; keep the rest of the
    // local record (model, prompts, skills…) current as well.
    const bot = findBot(st.botId);
    if (bot && updated && typeof updated === "object") Object.assign(bot, updated);
    if (botAutosave === st) setBotAutosaveStatus("Saved");
  } catch (e) {
    if (botAutosave === st) setBotAutosaveStatus("Not saved: " + (e.message || e), true);
    toast(e.message || String(e), "error");
  } finally {
    st.saving = false;
    if (st.again) {
      st.again = false;
      void runBotAutosave(st);
    }
  }
}

// Called before the modal's contents are replaced or cleared: saves any edit
// still waiting on its timer, then refreshes the Pod list once if this modal
// saved anything.
function flushBotAutosaveOnTeardown() {
  const st = botAutosave;
  if (!st) return;
  botAutosave = null;
  void runBotAutosave(st).then(() => {
    if (st.savedAny) void refreshPods();
  });
}

async function saveBot(form) {
  const podId = form.dataset.podId;
  const botId = form.dataset.botId || "";
  if (botId) {
    // Existing bots autosave; submitting (Enter) just saves immediately.
    if (botAutosave && botAutosave.form === form) await runBotAutosave(botAutosave);
    return;
  }
  const body = collectBotBody(form);
  let created = null;
  try {
    if (!body.name && body.display_name) {
      body.name = slugifyPodInput(body.display_name);
    }
    if (!body.name) {
      toast("Name (slug) is required", "error");
      return;
    }
    created = await api(`/api/pods/${podId}/bots`, { method: "POST", body });
    if (state.closedPods.delete(podId)) persistClosedPods();
    toast("Bot created", "ok");
    closeModal();
    await refreshPods();
    if (created && created.id) selectBot(created.id);
  } catch (e) {
    toast(e.message, "error");
  }
}

async function createWebhook(form) {
  const podId = form.dataset.podId;
  const fd = new FormData(form);
  const get = (k) => String(fd.get(k) || "").trim();
  const body = {
    slug: get("slug"),
    target_bot_id: get("target_bot_id"),
    secret_mode: get("secret_mode") || "bearer",
    secret_value: get("secret_value"),
    prompt_template: get("prompt_template"),
    enabled: true,
  };
  if (!body.slug || !body.target_bot_id) {
    toast("Slug and target bot are required", "error");
    return;
  }
  try {
    const wh = await api(`/api/pods/${podId}/webhooks`, { method: "POST", body });
    toast(`Webhook created: ${webhookURL(wh.slug)}`, "ok");
    loadPodWebhooksPane(podId, $("#modal-root"));
  } catch (e) {
    toast(e.message, "error");
  }
}

async function installSkill(form) {
  const scope = form.dataset.scope;
  const podId = form.dataset.podId || "";
  const fd = new FormData(form);
  const repoURL = String(fd.get("repo_url") || "").trim();
  const ref = String(fd.get("ref") || "").trim();
  if (!repoURL) {
    toast("Repo URL is required", "error");
    return;
  }
  const body = { scope, repo_url: repoURL };
  if (ref) body.ref = ref;
  if (scope === "pod" && podId) body.pod_id = podId;
  try {
    await api("/api/skills/install", { method: "POST", body });
    toast("Skill repository installed", "ok");
    closeModal();
  } catch (e) {
    toast(e.message, "error");
  }
}

async function openAccountImageSettingsModal() {
  openModal("Account · Image Generation", `<div class="muted small"><span class="spinner"></span> Loading image generation settings…</div>`);
  await reloadAccountImageSettingsModalBody();
}

// --- Account Profile & Admin Users/Invites modals ---------------------------

function formatQuotaLimit(val, unit = "") {
  const n = Number(val) || 0;
  if (n <= 0) return "Unlimited";
  return unit ? `${n} ${unit}` : String(n);
}

async function openAccountProfileModal({ welcome = false } = {}) {
  openModal(welcome ? "Welcome to Ratchet — Customize Your Account" : "Account Profile", `<div class="muted small"><span class="spinner"></span> Loading account profile…</div>`);
  const mb = $("#modal-root .modal-body");
  if (!mb) return;
  try {
    const p = await api("/api/account/profile");
    const roleBadge = p.role === "admin"
      ? `<span class="badge role-admin">Admin</span>`
      : `<span class="badge">User</span>`;
    mb.innerHTML = `
      ${welcome ? `<div class="admin-banner" style="margin-bottom:14px"><strong>Your passkey is registered and you're signed in.</strong> Set your display name and email below — you can update these anytime from the account menu. Your username was set at sign-up.</div>` : ""}
      <form data-form="account-profile">
        <div class="field-row">
          ${field("Username", `<input type="text" value="${escAttr(p.username || "")}" readonly disabled spellcheck="false" autocomplete="username">`, "Used for sign-in and mentions. Only an admin can change it.")}
          ${field("Display name", `<input type="text" name="display_name" value="${escAttr(p.display_name || "")}" placeholder="${escAttr(p.username || "")}">`, "Shown in the header and chat threads.")}
        </div>
        ${field("Email (optional)", `<input type="email" name="email" value="${escAttr(p.email || "")}" placeholder="you@example.com">`, "Optional contact email on your profile.")}
        <div class="profile-meta-box">
          <div class="profile-meta-row"><span class="muted small">Role</span><span>${roleBadge}</span></div>
          <div class="profile-meta-row"><span class="muted small">Account ID</span><span class="mono small muted">${esc(p.id || "")}</span></div>
          <div class="profile-meta-row"><span class="muted small">Max Pods</span><span class="mono small">${esc(formatQuotaLimit(p.max_pods))}</span></div>
          <div class="profile-meta-row"><span class="muted small">Max Running Pods</span><span class="mono small">${esc(formatQuotaLimit(p.max_running_pods))}</span></div>
          <div class="profile-meta-row"><span class="muted small">Max Total CPUs</span><span class="mono small">${esc(formatQuotaLimit(p.max_total_cpus, "vCPU"))}</span></div>
          <div class="profile-meta-row"><span class="muted small">Max Total Memory</span><span class="mono small">${esc(formatQuotaLimit(p.max_total_memory_mb, "MiB"))}</span></div>
        </div>
        <div style="display:flex; justify-content:flex-end; gap:8px; margin-top:16px">
          <button type="button" class="btn ghost" data-action="close-modal">${welcome ? "Skip for now" : "Cancel"}</button>
          <button type="submit" class="btn primary">Save Profile</button>
        </div>
      </form>`;
  } catch (e) {
    mb.innerHTML = `<div class="ws-error">${esc(e.message || String(e))}</div>`;
  }
}

async function saveAccountProfile(form) {
  const fd = new FormData(form);
  // The username is read-only here; only display name and email are saved.
  const body = {
    display_name: String(fd.get("display_name") || "").trim(),
    email: String(fd.get("email") || "").trim(),
  };
  const btn = form.querySelector('button[type="submit"]');
  if (btn) btn.disabled = true;
  try {
    await api("/api/account/profile", { method: "PUT", body });
    try {
      updateMe(await api("/api/me"));
      renderHeader();
    } catch { /* ignore */ }
    toast("Profile updated", "ok");
    closeModal();
  } catch (e) {
    toast(e.message || String(e), "error");
  } finally {
    if (btn) btn.disabled = false;
  }
}

let adminUsersCache = [];
let adminLastLink = null; // { kind: "invite"|"recovery", url, label, expires_at }

async function openAdminUsersModal() {
  if (!isAdmin()) {
    toast("Administrator role required", "error");
    return;
  }
  adminLastLink = null;
  openModal("Users & Invites", `<div class="muted small"><span class="spinner"></span> Loading users and invites…</div>`);
  await reloadAdminUsersModalBody();
}

async function reloadAdminUsersModalBody() {
  const mb = $("#modal-root .modal-body");
  if (!mb) return;
  try {
    const [uRes, iRes] = await Promise.all([api("/api/admin/users"), api("/api/admin/invites")]);
    const users = Array.isArray(uRes && uRes.users) ? uRes.users : [];
    const invites = Array.isArray(iRes && iRes.invites) ? iRes.invites : [];
    adminUsersCache = users;

    const linkBanner = adminLastLink
      ? `<div class="admin-link-box">
          <div class="admin-link-head">
            <strong>${esc(adminLastLink.label)}</strong>
            <span class="muted small">Expires ${esc(fmtDate(adminLastLink.expires_at))}</span>
          </div>
          <div class="admin-link-row">
            <input type="text" readonly class="mono small" id="admin-generated-url" value="${escAttr(adminLastLink.url)}">
            <button type="button" class="btn primary small" data-action="copy-admin-link">Copy Link</button>
          </div>
          <div class="small muted">Single-use link. Send it directly to the recipient — they will register their FIDO2 passkey first.</div>
        </div>`
      : "";

    const invitesHtml = invites.length
      ? `<div class="list">${invites
          .map((inv) => {
            // Recovery links name the account by immutable user ID; show its username.
            const target = inv.purpose === "enroll" ? users.find((u) => u.id === inv.user) : null;
            const label = target ? `@${target.username}` : inv.user ? `@${inv.user}` : "Any username";
            const purposeBadge = inv.purpose === "enroll"
              ? `<span class="badge cred-vault">Recovery</span>`
              : `<span class="badge cred-login">${esc(inv.role || "user")}</span>`;
            const quotaBits = [
              inv.max_pods > 0 ? `pods≤${inv.max_pods}` : "",
              inv.max_running_pods > 0 ? `run≤${inv.max_running_pods}` : "",
              inv.max_total_cpus > 0 ? `cpu≤${inv.max_total_cpus}` : "",
              inv.max_total_memory_mb > 0 ? `ram≤${inv.max_total_memory_mb}MiB` : "",
            ].filter(Boolean).join(" · ");
            return `<div class="list-item">
              <div class="grow">
                <div class="title">${esc(label)} ${purposeBadge}</div>
                <div class="sub">Expires ${esc(fmtDate(inv.expires_at))}${quotaBits ? ` · ${esc(quotaBits)}` : ""}</div>
              </div>
              <button type="button" class="btn small danger" data-action="admin-delete-invite" data-invite-id="${escAttr(inv.id)}">Revoke</button>
            </div>`;
          })
          .join("")}</div>`
      : `<div class="muted small">No pending unused invites.</div>`;

    const myID = (state.me && state.me.user) || "";
    const usersHtml = users.length
      ? `<div class="list">${users
          .map((u) => {
            const isSelf = u.id === myID;
            const roleBadge = u.role === "admin"
              ? `<span class="badge role-admin">Admin</span>`
              : `<span class="badge">User</span>`;
            const statusBadge = u.disabled
              ? `<span class="badge role-disabled">Disabled</span>`
              : "";
            const selfBadge = isSelf ? `<span class="badge cred-current">You</span>` : "";
            const quotaBits = [
              `${u.pod_count || 0}${u.max_pods > 0 ? "/" + u.max_pods : ""} pods`,
              `${u.credential_count || 0} key${u.credential_count === 1 ? "" : "s"}`,
              `${u.session_count || 0} session${u.session_count === 1 ? "" : "s"}`,
              u.max_running_pods > 0 ? `run≤${u.max_running_pods}` : "",
              u.max_total_cpus > 0 ? `cpu≤${u.max_total_cpus}` : "",
              u.max_total_memory_mb > 0 ? `ram≤${u.max_total_memory_mb}MiB` : "",
            ].filter(Boolean).join(" · ");
            return `<div class="list-item">
              <div class="grow">
                <div class="title">${esc(u.display_name || u.username)} <span class="muted small">@${esc(u.username)}</span> ${roleBadge}${statusBadge}${selfBadge}</div>
                <div class="sub">${esc(quotaBits)}${u.email ? ` · ${esc(u.email)}` : ""}</div>
              </div>
              <div style="display:flex; gap:6px; flex-wrap:wrap; justify-content:flex-end">
                <button type="button" class="btn small" data-action="admin-edit-user" data-user-id="${escAttr(u.id)}">Edit</button>
                ${!u.disabled ? `<button type="button" class="btn small ghost" data-action="admin-recovery-link" data-user-id="${escAttr(u.id)}" title="Mint a one-time passkey recovery link">Recovery Link</button>` : ""}
                ${u.session_count > 0 ? `<button type="button" class="btn small danger" data-action="admin-revoke-user-sessions" data-user-id="${escAttr(u.id)}">Sign Out</button>` : ""}
              </div>
            </div>`;
          })
          .join("")}</div>`
      : `<div class="muted small">No users yet.</div>`;

    mb.innerHTML = `
      ${linkBanner}
      <div class="admin-section">
        <div class="admin-section-title">Invite a New User</div>
        <div class="muted small" style="margin-bottom:10px">Single-use invite link. The recipient registers a FIDO2 passkey first, then customizes their account.</div>
        <form data-form="admin-create-invite">
          <div class="field-row">
            ${field("Suggested username (optional)", `<input type="text" name="username" placeholder="alice" spellcheck="false">`)}
            ${field("Role", `<select name="role"><option value="user" selected>User (isolated tenant)</option><option value="admin">Admin</option></select>`)}
            ${field("Expires (hours)", `<input type="number" name="ttl_hours" min="1" max="720" value="24">`)}
          </div>
          <div class="field-row">
            ${field("Max Pods (0 = default)", `<input type="number" name="max_pods" min="0" value="0">`)}
            ${field("Max Running Pods", `<input type="number" name="max_running_pods" min="0" value="0">`)}
            ${field("Max CPUs", `<input type="number" name="max_total_cpus" min="0" step="0.5" value="0">`)}
            ${field("Max Memory (MiB)", `<input type="number" name="max_total_memory_mb" min="0" step="256" value="0">`)}
          </div>
          <button type="submit" class="btn primary small">Create Single-Use Invite Link</button>
        </form>
      </div>
      <div class="admin-section">
        <div class="admin-section-title">Pending Invites (${invites.length})</div>
        ${invitesHtml}
      </div>
      <div class="admin-section">
        <div class="admin-section-title">Users (${users.length})</div>
        ${usersHtml}
      </div>`;
  } catch (e) {
    mb.innerHTML = `<div class="ws-error">${esc(e.message || String(e))}</div>`;
  }
}

async function createAdminInvite(form) {
  const fd = new FormData(form);
  const ttlHours = Math.max(1, parseInt(String(fd.get("ttl_hours") || "24"), 10) || 24);
  const body = {
    username: String(fd.get("username") || "").trim(),
    role: String(fd.get("role") || "user").trim(),
    ttl_seconds: ttlHours * 3600,
    max_pods: Math.max(0, parseInt(String(fd.get("max_pods") || "0"), 10) || 0),
    max_running_pods: Math.max(0, parseInt(String(fd.get("max_running_pods") || "0"), 10) || 0),
    max_total_cpus: Math.max(0, parseFloat(String(fd.get("max_total_cpus") || "0")) || 0),
    max_total_memory_mb: Math.max(0, parseInt(String(fd.get("max_total_memory_mb") || "0"), 10) || 0),
  };
  const btn = form.querySelector('button[type="submit"]');
  if (btn) btn.disabled = true;
  try {
    const res = await api("/api/admin/invites", { method: "POST", body });
    adminLastLink = {
      kind: "invite",
      url: res.url || "",
      label: `Invite Link Created${res.username ? ` (@${res.username})` : ""}`,
      expires_at: res.expires_at,
    };
    toast("Invite link created", "ok");
    await reloadAdminUsersModalBody();
  } catch (e) {
    toast(e.message || String(e), "error");
    if (btn) btn.disabled = false;
  }
}

async function revokeAdminInvite(inviteId) {
  try {
    await api(`/api/admin/invites/${encodeURIComponent(inviteId)}`, { method: "DELETE" });
    toast("Invite revoked", "ok");
    await reloadAdminUsersModalBody();
  } catch (e) {
    toast(e.message || String(e), "error");
  }
}

async function mintAdminRecoveryLink(userId) {
  try {
    const res = await api(`/api/admin/users/${encodeURIComponent(userId)}/recovery-link`, { method: "POST", body: {} });
    adminLastLink = {
      kind: "recovery",
      url: res.url || "",
      label: `Passkey Recovery Link (@${res.username || userId})`,
      expires_at: res.expires_at,
    };
    toast("Recovery link created (expires in 30m)", "ok");
    await reloadAdminUsersModalBody();
  } catch (e) {
    toast(e.message || String(e), "error");
  }
}

async function revokeAdminUserSessions(userId) {
  try {
    await api(`/api/admin/users/${encodeURIComponent(userId)}/sessions`, { method: "DELETE" });
    toast("User sessions revoked", "ok");
    await reloadAdminUsersModalBody();
  } catch (e) {
    toast(e.message || String(e), "error");
  }
}

function openAdminEditUserModal(userId) {
  const u = adminUsersCache.find((x) => x.id === userId);
  if (!u) return;
  const body = `
    <form data-form="admin-edit-user" data-user-id="${escAttr(u.id)}">
      <div class="muted small" style="margin-bottom:12px">Editing <strong>${esc(u.display_name || u.username)}</strong> (<span class="mono">@${esc(u.username)}</span>)</div>
      ${field("Username", `<input type="text" name="username" value="${escAttr(u.username || "")}" required spellcheck="false" autocomplete="off">`, "Renaming keeps the account's passkeys, Pods and data. Passkey pickers may keep showing the old name.")}
      <div class="field-row">
        ${field("Role", `<select name="role"><option value="user" ${u.role !== "admin" ? "selected" : ""}>User</option><option value="admin" ${u.role === "admin" ? "selected" : ""}>Admin</option></select>`)}
        <div class="field" style="display:flex; align-items:flex-end; padding-bottom:6px">
          <label class="toggle">
            <input type="checkbox" name="disabled" ${u.disabled ? "checked" : ""}>
            <span class="track"></span>
            <span class="label">Account disabled (revokes all sessions)</span>
          </label>
        </div>
      </div>
      <div class="field-row">
        ${field("Max Pods (0 = default)", `<input type="number" name="max_pods" min="0" value="${Number(u.max_pods) || 0}">`)}
        ${field("Max Running Pods", `<input type="number" name="max_running_pods" min="0" value="${Number(u.max_running_pods) || 0}">`)}
      </div>
      <div class="field-row">
        ${field("Max Total CPUs", `<input type="number" name="max_total_cpus" min="0" step="0.5" value="${Number(u.max_total_cpus) || 0}">`)}
        ${field("Max Total Memory (MiB)", `<input type="number" name="max_total_memory_mb" min="0" step="256" value="${Number(u.max_total_memory_mb) || 0}">`)}
      </div>
      <div style="display:flex; justify-content:flex-end; gap:8px; margin-top:16px">
        <button type="button" class="btn ghost" data-action="open-admin-users">Back</button>
        <button type="submit" class="btn primary">Save User</button>
      </div>
    </form>`;
  openModal(`Edit User · @${u.username}`, body);
}

async function saveAdminEditUser(form) {
  const userId = form.dataset.userId;
  const fd = new FormData(form);
  const body = {
    username: String(fd.get("username") || "").trim().toLowerCase(),
    role: String(fd.get("role") || "user").trim(),
    disabled: Boolean(form.querySelector('[name="disabled"]')?.checked),
    max_pods: Math.max(0, parseInt(String(fd.get("max_pods") || "0"), 10) || 0),
    max_running_pods: Math.max(0, parseInt(String(fd.get("max_running_pods") || "0"), 10) || 0),
    max_total_cpus: Math.max(0, parseFloat(String(fd.get("max_total_cpus") || "0")) || 0),
    max_total_memory_mb: Math.max(0, parseInt(String(fd.get("max_total_memory_mb") || "0"), 10) || 0),
  };
  const btn = form.querySelector('button[type="submit"]');
  if (btn) btn.disabled = true;
  try {
    if (!body.username) {
      toast("Username cannot be empty", "error");
      if (btn) btn.disabled = false;
      return;
    }
    await api(`/api/admin/users/${encodeURIComponent(userId)}`, { method: "PUT", body });
    if (userId === (state.me && state.me.user)) {
      try {
        updateMe(await api("/api/me"));
        renderHeader();
      } catch { /* ignore */ }
    }
    toast("User updated", "ok");
    await openAdminUsersModal();
  } catch (e) {
    toast(e.message || String(e), "error");
    if (btn) btn.disabled = false;
  }
}

async function reloadAccountImageSettingsModalBody() {
  const mb = $("#modal-root .modal-body");
  if (!mb) return;
  try {
    const cfg = await api("/api/account/image-settings");
    const hasKey = Boolean(cfg && cfg.has_api_key);
    const hint = (cfg && cfg.api_key_hint) || "configured";
    const defBase = (cfg && cfg.default_base_url) || "https://api.openai.com/v1";
    const defModel = (cfg && cfg.default_model) || "gpt-image-1";
    const savedModel = (cfg && cfg.image_model) || "";
    const initialModelOpt = savedModel
      ? `<option value="${escAttr(savedModel)}" selected>${esc(savedModel)}</option>`
      : `<option value="">Enter API key to load models…</option>`;
    mb.innerHTML = `
      <form data-form="account-image-settings" data-has-key="${hasKey ? "1" : "0"}" data-saved-model="${escAttr(savedModel)}">
        <div class="small muted" style="margin:0 0 12px; line-height:1.5">
          Configure an optional OpenAI-compatible image pipeline on your user account (<strong>${esc((cfg && cfg.user) || (state.me && state.me.user) || "account")}</strong>).
          Stored server-side at the account level — never exposed inside Pod container environment variables — and usable by any bot via <code>generate_image</code> as well as <strong>Goldeneye</strong> 3D character UV texture generation.
        </div>
        ${field(
          `API key ${hasKey ? `(saved: ${hint})` : "(optional)"}`,
          `<input type="password" name="image_api_key" autocomplete="new-password" placeholder="${escAttr(hasKey ? `Saved (${hint}) — leave blank to keep existing key` : "sk-…")}">`,
          hasKey ? "Enter a new key to replace the saved key, or use Clear Saved Key below." : "OpenAI or OpenAI-compatible API bearer key."
        )}
        <div class="field-row">
          ${field(
            "Base URL (optional)",
            `<input type="text" name="image_base_url" value="${escAttr((cfg && cfg.image_base_url) || "")}" placeholder="${escAttr(defBase)}">`,
            `Defaults to ${defBase}`
          )}
          ${field(
            "Image model",
            `<div style="display:flex; gap:6px; align-items:center"><select name="image_model" id="account-image-model-select" style="flex:1">${initialModelOpt}</select><button type="button" class="btn small" id="account-image-models-refresh" data-action="refresh-account-image-models" title="Fetch available image models">↻ Load</button></div>`,
            `<span id="account-image-models-hint">${savedModel ? `Defaults to ${esc(savedModel)}` : `Defaults to ${esc(defModel)} (e.g. gpt-image-1, dall-e-3)`}</span>`
          )}
        </div>
        <div style="display:flex; align-items:center; gap:8px; justify-content:space-between; margin-top:16px; flex-wrap:wrap">
          <a class="btn ghost small" href="/goldeneye.html" target="_blank" rel="noopener">🎭 Open Goldeneye 3D UV Studio ↗</a>
          <div style="display:flex; gap:8px; align-items:center; margin-left:auto">
            ${hasKey ? `<button type="button" class="btn danger small" data-action="clear-account-image-key">Clear Saved Key</button>` : ""}
            <button type="button" class="btn ghost" data-action="close-modal">Cancel</button>
            <button type="submit" class="btn primary">Save Settings</button>
          </div>
        </div>
      </form>`;
    const form = mb.querySelector('form[data-form="account-image-settings"]');
    if (form) {
      let modelDebounce = 0;
      const scheduleModels = () => {
        clearTimeout(modelDebounce);
        modelDebounce = setTimeout(() => void refreshAccountImageModels(form), 350);
      };
      form.querySelectorAll('[name="image_api_key"], [name="image_base_url"]').forEach((inp) => {
        inp.addEventListener("input", scheduleModels);
        inp.addEventListener("paste", scheduleModels);
      });
      const refreshBtn = form.querySelector('[data-action="refresh-account-image-models"]');
      if (refreshBtn) refreshBtn.addEventListener("click", () => void refreshAccountImageModels(form, { manual: true }));
      const cfgBase = (cfg && cfg.image_base_url) || "";
      if (hasKey || (cfgBase && !/api\.openai\.com/i.test(cfgBase))) {
        void refreshAccountImageModels(form);
      }
    }
  } catch (e) {
    mb.innerHTML = `<div class="ws-error">${esc(e.message || String(e))}</div>`;
  }
}

let refreshAccountImageModelsSeq = 0;

async function refreshAccountImageModels(form, opts = {}) {
  if (!form) return;
  const select = form.querySelector("#account-image-model-select");
  const hint = form.querySelector("#account-image-models-hint");
  const refreshBtn = form.querySelector("#account-image-models-refresh");
  const baseURL = ((form.querySelector('[name="image_base_url"]') || {}).value || "").trim();
  const typedKey = ((form.querySelector('[name="image_api_key"]') || {}).value || "").trim();
  const hasSavedKey = form.dataset.hasKey === "1";
  const effectiveIsOpenAI = !baseURL || /api\.openai\.com/i.test(baseURL);

  if (effectiveIsOpenAI && !typedKey && !hasSavedKey) {
    if (select) {
      select.innerHTML = `<option value="">Enter an API key above to load models…</option>`;
      select.disabled = true;
    }
    if (hint) hint.textContent = "Models load automatically once you paste your API key.";
    return;
  }

  const reqId = ++refreshAccountImageModelsSeq;
  if (hint) hint.textContent = "Loading available models…";
  if (refreshBtn) refreshBtn.disabled = true;

  try {
    const reqBody = { image_base_url: baseURL };
    if (typedKey) reqBody.image_api_key = typedKey;
    const res = await api("/api/account/image-settings/models", { method: "POST", body: reqBody });
    if (reqId !== refreshAccountImageModelsSeq) return;
    if (Array.isArray(res && res.models) && res.models.length > 0) {
      const prevVal = (select && select.value) || form.dataset.savedModel || "";
      let selectedModel = res.recommended || res.models[0];
      if (prevVal && res.models.includes(prevVal)) selectedModel = prevVal;
      if (select) {
        select.innerHTML = res.models
          .map((m) => `<option value="${escAttr(m)}" ${m === selectedModel ? "selected" : ""}>${esc(m)}</option>`)
          .join("");
        select.disabled = false;
      }
      if (hint) {
        if (prevVal && prevVal !== selectedModel) {
          hint.textContent = `Model '${prevVal}' is not available on this key — auto-selected ${selectedModel} (${res.models.length} available)`;
        } else {
          hint.textContent = `${res.models.length} image model${res.models.length === 1 ? "" : "s"} available`;
        }
      }
    } else {
      throw new Error("No image models returned for this key.");
    }
  } catch (e) {
    if (reqId !== refreshAccountImageModelsSeq) return;
    if (hint) hint.textContent = e.message || String(e);
    if (select) {
      const prevVal = select.value || form.dataset.savedModel || "";
      const fallback = ["dall-e-3", "gpt-image-1", "dall-e-2"];
      if (prevVal && !fallback.includes(prevVal)) fallback.push(prevVal);
      select.innerHTML = fallback
        .map((m) => `<option value="${escAttr(m)}" ${m === prevVal ? "selected" : ""}>${esc(m)}</option>`)
        .join("");
      select.disabled = false;
    }
  } finally {
    if (reqId === refreshAccountImageModelsSeq && refreshBtn) refreshBtn.disabled = false;
  }
}

async function saveAccountImageSettings(form) {
  const fd = new FormData(form);
  const rawKey = String(fd.get("image_api_key") || "").trim();
  const baseURL = String(fd.get("image_base_url") || "").trim();
  const model = String(fd.get("image_model") || "").trim();
  const body = {
    image_base_url: baseURL,
    image_model: model,
  };
  if (rawKey !== "") {
    body.image_api_key = rawKey;
  }
  try {
    await api("/api/account/image-settings", { method: "PUT", body });
    try {
      updateMe(await api("/api/me"));
    } catch {
      /* ignore */
    }
    renderHeader();
    toast("Account image generation settings saved", "ok");
    closeModal();
  } catch (e) {
    toast(e.message, "error");
  }
}

async function clearAccountImageKey() {
  try {
    const form = $('#modal-root form[data-form="account-image-settings"]');
    const baseURL = form ? String(new FormData(form).get("image_base_url") || "").trim() : "";
    const model = form ? String(new FormData(form).get("image_model") || "").trim() : "";
    await api("/api/account/image-settings", {
      method: "PUT",
      body: { image_base_url: baseURL, image_model: model, clear_api_key: true },
    });
    try {
      updateMe(await api("/api/me"));
    } catch {
      /* ignore */
    }
    renderHeader();
    toast("Saved image API key cleared", "ok");
    await reloadAccountImageSettingsModalBody();
  } catch (e) {
    toast(e.message, "error");
  }
}

// ---------------------------------------------------------------------------
// Zero-dependency QR code encoder — Byte mode, ECC L/M, Versions 1-10.
//
// Encodes a short string (the ratchet-push:// pairing URI) into a boolean
// matrix so desktop-to-phone pairing works with no external CDN/library.
// ---------------------------------------------------------------------------

const QR_GF_EXP = new Uint8Array(512);
const QR_GF_LOG = new Uint8Array(256);
(() => {
  let x = 1;
  for (let i = 0; i < 255; i++) {
    QR_GF_EXP[i] = x;
    QR_GF_LOG[x] = i;
    x <<= 1;
    if (x & 0x100) x ^= 0x11d; // GF(256), primitive polynomial x^8+x^4+x^3+x^2+1
  }
  for (let i = 255; i < 512; i++) QR_GF_EXP[i] = QR_GF_EXP[i - 255];
})();

function qrGfMul(a, b) {
  if (a === 0 || b === 0) return 0;
  return QR_GF_EXP[QR_GF_LOG[a] + QR_GF_LOG[b]];
}

function qrGenPoly(degree) {
  let poly = [1];
  for (let i = 0; i < degree; i++) {
    const a = QR_GF_EXP[i]; // α^i
    const next = new Array(poly.length + 1).fill(0);
    for (let j = 0; j < poly.length; j++) {
      next[j] ^= qrGfMul(poly[j], a);
      next[j + 1] ^= poly[j];
    }
    poly = next;
  }
  return poly;
}

function qrRsRemainder(data, ecCount) {
  // qrGenPoly returns the monic generator polynomial with ASCENDING
  // coefficients ([g0, g1, ..., 1]); polynomial long division works on
  // DESCENDING order ([1, g_{t-1}, ..., g0]), so reverse it here.
  const gen = qrGenPoly(ecCount).slice().reverse();
  const res = new Array(data.length + ecCount).fill(0);
  for (let i = 0; i < data.length; i++) res[i] = data[i];
  for (let i = 0; i < data.length; i++) {
    const f = res[i];
    if (f === 0) continue;
    for (let j = 0; j < gen.length; j++) res[i + j] ^= qrGfMul(gen[j], f);
  }
  return res.slice(data.length);
}

// [version] -> ecl(0=L,1=M) -> { ec, groups: [[blockCount, dataPerBlock], ...] }
const QR_BLOCKS = {
  1: { 0: { ec: 7, groups: [[1, 19]] }, 1: { ec: 10, groups: [[1, 16]] } },
  2: { 0: { ec: 10, groups: [[1, 34]] }, 1: { ec: 16, groups: [[1, 28]] } },
  3: { 0: { ec: 15, groups: [[1, 55]] }, 1: { ec: 26, groups: [[1, 44]] } },
  4: { 0: { ec: 20, groups: [[1, 80]] }, 1: { ec: 18, groups: [[2, 32]] } },
  5: { 0: { ec: 26, groups: [[1, 108]] }, 1: { ec: 24, groups: [[2, 43]] } },
  6: { 0: { ec: 18, groups: [[2, 68]] }, 1: { ec: 16, groups: [[4, 27]] } },
  7: { 0: { ec: 20, groups: [[2, 78]] }, 1: { ec: 18, groups: [[4, 31]] } },
  8: { 0: { ec: 24, groups: [[2, 97]] }, 1: { ec: 22, groups: [[2, 38], [2, 39]] } },
  9: { 0: { ec: 30, groups: [[2, 116]] }, 1: { ec: 22, groups: [[3, 36], [2, 37]] } },
  10: { 0: { ec: 18, groups: [[2, 68], [2, 69]] }, 1: { ec: 26, groups: [[4, 43], [1, 44]] } },
};

const QR_ALIGN = {
  2: [6, 18], 3: [6, 22], 4: [6, 26], 5: [6, 30], 6: [6, 34],
  7: [6, 22, 38], 8: [6, 24, 42], 9: [6, 26, 46], 10: [6, 28, 50],
};

function qrDataCodewords(version, ecl) {
  return QR_BLOCKS[version][ecl].groups.reduce((s, g) => s + g[0] * g[1], 0);
}

function qrUtf8(str) {
  const out = [];
  for (const ch of String(str)) {
    const cp = ch.codePointAt(0);
    if (cp < 0x80) out.push(cp);
    else if (cp < 0x800) out.push(0xc0 | (cp >> 6), 0x80 | (cp & 0x3f));
    else if (cp < 0x10000) out.push(0xe0 | (cp >> 12), 0x80 | ((cp >> 6) & 0x3f), 0x80 | (cp & 0x3f));
    else out.push(0xf0 | (cp >> 18), 0x80 | ((cp >> 12) & 0x3f), 0x80 | ((cp >> 6) & 0x3f), 0x80 | (cp & 0x3f));
  }
  return out;
}

function qrBuildDataCodewords(text, version, ecl) {
  const bytes = qrUtf8(text);
  const totalBits = qrDataCodewords(version, ecl) * 8;
  const countBits = version < 10 ? 8 : 16;
  const bits = [];
  const push = (val, n) => {
    for (let i = n - 1; i >= 0; i--) bits.push((val >>> i) & 1);
  };
  push(0x4, 4); // Byte mode indicator
  push(bytes.length, countBits);
  for (const b of bytes) push(b, 8);
  // Terminator (up to 4 zero bits)
  const term = Math.min(4, totalBits - bits.length);
  push(0, term);
  // Pad to a whole byte
  while (bits.length % 8 !== 0) bits.push(0);
  // Alternate pad codewords 0xEC / 0x11
  const pads = [0xec, 0x11];
  let p = 0;
  while (bits.length < totalBits) {
    push(pads[p & 1], 8);
    p++;
  }
  const out = [];
  for (let i = 0; i < bits.length; i += 8) {
    let v = 0;
    for (let j = 0; j < 8; j++) v = (v << 1) | bits[i + j];
    out.push(v);
  }
  return out;
}

function qrInterleave(dataCodewords, version, ecl) {
  const info = QR_BLOCKS[version][ecl];
  const blocks = [];
  let off = 0;
  for (const g of info.groups) {
    for (let i = 0; i < g[0]; i++) {
      const d = dataCodewords.slice(off, off + g[1]);
      off += g[1];
      blocks.push({ d, ec: qrRsRemainder(d, info.ec) });
    }
  }
  const out = [];
  const maxD = blocks.reduce((m, b) => Math.max(m, b.d.length), 0);
  for (let i = 0; i < maxD; i++) for (const b of blocks) if (i < b.d.length) out.push(b.d[i]);
  for (let i = 0; i < info.ec; i++) for (const b of blocks) out.push(b.ec[i]);
  return out;
}

function qrFormatBits(ecl, mask) {
  const eclBits = ecl === 0 ? 1 : 0; // L = 01, M = 00
  const data = (eclBits << 3) | mask;
  let rem = data << 10;
  for (let bit = 14; bit >= 10; bit--) if ((rem >>> bit) & 1) rem ^= 0x537 << (bit - 10);
  return ((data << 10) | rem) ^ 0x5412;
}

function qrVersionBits(version) {
  let rem = version << 12;
  for (let bit = 17; bit >= 12; bit--) if ((rem >>> bit) & 1) rem ^= 0x1f25 << (bit - 12);
  return (version << 12) | rem;
}

function qrMaskBit(mask, r, c) {
  switch (mask) {
    case 0: return (r + c) % 2 === 0;
    case 1: return r % 2 === 0;
    case 2: return c % 3 === 0;
    case 3: return (r + c) % 3 === 0;
    case 4: return (Math.floor(r / 2) + Math.floor(c / 3)) % 2 === 0;
    case 5: return ((r * c) % 2) + ((r * c) % 3) === 0;
    case 6: return (((r * c) % 2) + ((r * c) % 3)) % 2 === 0;
    case 7: return (((r + c) % 2) + ((r * c) % 3)) % 2 === 0;
  }
  return false;
}

function qrPenalty(m) {
  const size = m.length;
  let p = 0;
  // N1: runs of same color (≥ 5)
  for (let row = 0; row < size; row++) {
    let sameCol = 0;
    let sameRow = 0;
    let lastCol = null;
    let lastRow = null;
    for (let col = 0; col < size; col++) {
      const v1 = m[row][col];
      if (v1 === lastCol) sameCol++;
      else {
        if (sameCol >= 5) p += 3 + (sameCol - 5);
        lastCol = v1;
        sameCol = 1;
      }
      const v2 = m[col][row];
      if (v2 === lastRow) sameRow++;
      else {
        if (sameRow >= 5) p += 3 + (sameRow - 5);
        lastRow = v2;
        sameRow = 1;
      }
    }
    if (sameCol >= 5) p += 3 + (sameCol - 5);
    if (sameRow >= 5) p += 3 + (sameRow - 5);
  }
  // N2: 2x2 blocks of the same color
  for (let row = 0; row < size - 1; row++) {
    for (let col = 0; col < size - 1; col++) {
      const s = (m[row][col] ? 1 : 0) + (m[row][col + 1] ? 1 : 0) + (m[row + 1][col] ? 1 : 0) + (m[row + 1][col + 1] ? 1 : 0);
      if (s === 4 || s === 0) p += 3;
    }
  }
  // N3: finder-like 1:1:3:1:1 pattern with 4 light modules on either side
  // (detected as an 11-module window: 0000[1011101] or [1011101]0000).
  for (let row = 0; row < size; row++) {
    let bitsCol = 0;
    let bitsRow = 0;
    for (let col = 0; col < size; col++) {
      bitsCol = ((bitsCol << 1) & 0x7ff) | (m[row][col] ? 1 : 0);
      if (col >= 10 && (bitsCol === 0x5d0 || bitsCol === 0x05d)) p += 40;
      bitsRow = ((bitsRow << 1) & 0x7ff) | (m[col][row] ? 1 : 0);
      if (col >= 10 && (bitsRow === 0x5d0 || bitsRow === 0x05d)) p += 40;
    }
  }
  // N4: dark-module proportion (10 points per 5% deviation from 50%)
  let dark = 0;
  for (const row of m) for (const v of row) if (v) dark++;
  const k = Math.abs(Math.ceil((dark * 100) / (size * size) / 5) - 10);
  p += k * 10;
  return p;
}

function qrEncode(text, ecl) {
  const bytes = qrUtf8(text);
  let version = 0;
  for (let v = 1; v <= 10; v++) {
    const countBits = v < 10 ? 8 : 16;
    if (4 + countBits + bytes.length * 8 <= qrDataCodewords(v, ecl) * 8) {
      version = v;
      break;
    }
  }
  if (!version) throw new Error("Pairing URI too long to encode as a QR code");

  const size = 17 + 4 * version;
  const base = Array.from({ length: size }, () => new Array(size).fill(false));
  const reserved = Array.from({ length: size }, () => new Array(size).fill(false));
  const setFn = (r, c, v) => {
    if (r >= 0 && c >= 0 && r < size && c < size) {
      base[r][c] = v;
      reserved[r][c] = true;
    }
  };

  // Finder patterns + separators
  for (const [r0, c0] of [[0, 0], [0, size - 7], [size - 7, 0]]) {
    for (let r = -1; r <= 7; r++) {
      for (let c = -1; c <= 7; c++) {
        const rr = r0 + r;
        const cc = c0 + c;
        if (rr < 0 || cc < 0 || rr >= size || cc >= size) continue;
        const inside = r >= 0 && r <= 6 && c >= 0 && c <= 6;
        const dark = inside && (r === 0 || r === 6 || c === 0 || c === 6 || (r >= 2 && r <= 4 && c >= 2 && c <= 4));
        setFn(rr, cc, dark);
      }
    }
  }
  // Timing patterns
  for (let i = 8; i < size - 8; i++) {
    setFn(6, i, i % 2 === 0);
    setFn(i, 6, i % 2 === 0);
  }
  // Alignment patterns (version ≥ 2)
  if (version >= 2) {
    const pos = QR_ALIGN[version];
    for (const r of pos) {
      for (const c of pos) {
        if ((r <= 8 && c <= 8) || (r <= 8 && c >= size - 8) || (r >= size - 8 && c <= 8)) continue;
        for (let dr = -2; dr <= 2; dr++) {
          for (let dc = -2; dc <= 2; dc++) {
            setFn(r + dr, c + dc, Math.max(Math.abs(dr), Math.abs(dc)) !== 1);
          }
        }
      }
    }
  }
  // Dark module
  setFn(size - 8, 8, true);

  // Reserve format-info cells (values written per-mask below).
  // Copy 1 hugs the top-left finder; copy 2 spans the top-right (row 8) and
  // bottom-left (column 8) edges.
  for (let i = 0; i <= 5; i++) setFn(i, 8, false); // bits 0-5: (0..5, 8)
  setFn(7, 8, false); // bit 6
  setFn(8, 8, false); // bit 7
  setFn(8, 7, false); // bit 8
  for (let i = 9; i < 15; i++) setFn(8, 14 - i, false); // bits 9-14: (8, 5..0)
  for (let i = 0; i < 8; i++) setFn(8, size - 1 - i, false); // bits 0-7: (8, size-1..size-8)
  for (let i = 8; i < 15; i++) setFn(size - 15 + i, 8, false); // bits 8-14: (size-7..size-1, 8)
  // Reserve version-info cells (version ≥ 7)
  if (version >= 7) {
    for (let i = 0; i < 18; i++) {
      const a = size - 11 + (i % 3);
      const b = Math.floor(i / 3);
      setFn(a, b, false);
      setFn(b, a, false);
    }
  }

  // Build the codeword bit stream once
  const codewords = qrInterleave(qrBuildDataCodewords(text, version, ecl), version, ecl);
  const dataBits = [];
  for (const cw of codewords) for (let i = 7; i >= 0; i--) dataBits.push((cw >>> i) & 1);

  const writeFormat = (m, mask) => {
    const fmt = qrFormatBits(ecl, mask);
    // Copy 1 (around the top-left finder)
    for (let i = 0; i <= 5; i++) m[i][8] = ((fmt >>> i) & 1) !== 0; // bits 0-5: (0..5, 8)
    m[7][8] = ((fmt >>> 6) & 1) !== 0; // bit 6
    m[8][8] = ((fmt >>> 7) & 1) !== 0; // bit 7
    m[8][7] = ((fmt >>> 8) & 1) !== 0; // bit 8
    for (let i = 9; i < 15; i++) m[8][14 - i] = ((fmt >>> i) & 1) !== 0; // bits 9-14: (8, 5..0)
    // Copy 2 (top-right row 8, then bottom-left column 8)
    for (let i = 0; i < 8; i++) m[8][size - 1 - i] = ((fmt >>> i) & 1) !== 0; // bits 0-7: (8, size-1..size-8)
    for (let i = 8; i < 15; i++) m[size - 15 + i][8] = ((fmt >>> i) & 1) !== 0; // bits 8-14: (size-7..size-1, 8)
    m[size - 8][8] = true; // dark module
  };

  const writeVersion = (m) => {
    const vbits = qrVersionBits(version);
    for (let i = 0; i < 18; i++) {
      const bit = ((vbits >>> i) & 1) !== 0;
      const a = size - 11 + (i % 3);
      const b = Math.floor(i / 3);
      m[a][b] = bit;
      m[b][a] = bit;
    }
  };

  // Evaluate all 8 masks and keep the lowest-penalty matrix
  let best = null;
  let bestPenalty = Infinity;
  for (let mask = 0; mask < 8; mask++) {
    const m = base.map((row) => row.slice());
    let i = 0;
    for (let right = size - 1; right >= 1; right -= 2) {
      if (right === 6) right = 5;
      for (let vert = 0; vert < size; vert++) {
        for (let j = 0; j < 2; j++) {
          const c = right - j;
          const upward = ((right + 1) & 2) === 0;
          const r = upward ? size - 1 - vert : vert;
          if (!reserved[r][c]) {
            let bit = i < dataBits.length ? dataBits[i] !== 0 : false;
            if (qrMaskBit(mask, r, c)) bit = !bit;
            m[r][c] = bit;
            i++;
          }
        }
      }
    }
    writeFormat(m, mask);
    if (version >= 7) writeVersion(m);
    const pen = qrPenalty(m);
    if (pen < bestPenalty) {
      bestPenalty = pen;
      best = m;
    }
  }
  return best;
}

function qrSvg(matrix, scale = 4, margin = 4) {
  const size = matrix.length;
  const dim = (size + 2 * margin) * scale;
  const cells = [];
  for (let r = 0; r < size; r++) {
    for (let c = 0; c < size; c++) {
      if (matrix[r][c]) cells.push(`M${(c + margin) * scale},${(r + margin) * scale}h${scale}v${scale}h-${scale}z`);
    }
  }
  return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 ${dim} ${dim}" width="${dim}" height="${dim}" shape-rendering="crispEdges" role="img" aria-label="Pairing QR code"><rect x="0" y="0" width="${dim}" height="${dim}" fill="#ffffff"/><path d="${cells.join("")}" fill="#000000"/></svg>`;
}

// ---------------------------------------------------------------------------
// Notifications & Android App modal
// ---------------------------------------------------------------------------

let notifPairState = { code: "", pairUri: "", expiresAt: 0, label: "", timer: 0 };

async function openNotificationsModal() {
  openModal("Notifications & Android App", `<div class="muted small"><span class="spinner"></span> Loading…</div>`, {
    wide: true,
    onMount: (root) => reloadNotificationsBody(root),
  });
}

async function reloadNotificationsBody(root) {
  const bodyEl = (root || $("#modal-root")).querySelector(".modal-body");
  if (!bodyEl) return;
  let prefs = null;
  let devices = [];
  try {
    const [p, d] = await Promise.all([api("/api/account/notifications"), api("/api/push/devices")]);
    prefs = p;
    devices = Array.isArray(d && d.devices) ? d.devices : [];
  } catch (e) {
    bodyEl.innerHTML = `<div class="ws-error">${esc(e.message || String(e))}</div>`;
    return;
  }
  bodyEl.innerHTML = renderNotificationsBody(prefs, devices);
  startPairCountdown();
}

function renderNotificationsBody(prefs, devices) {
  return `
    <section class="notif-section">
      <h3 class="notif-h">📱 Pair Android App</h3>
      <div id="notif-pair-slot">${renderPairSection()}</div>
    </section>
    <section class="notif-section">
      <h3 class="notif-h">Paired Devices</h3>
      <div id="notif-devices-slot">${renderDevicesList(devices)}</div>
    </section>
    <section class="notif-section">
      <h3 class="notif-h">Notification Preferences</h3>
      ${renderNotificationPrefsForm(prefs)}
    </section>`;
}

function renderPairSection() {
  const st = notifPairState;
  if (st.pairUri) {
    const qr = (() => {
      try {
        return qrSvg(qrEncode(st.pairUri, 1)); // ECC M
      } catch {
        try {
          return qrSvg(qrEncode(st.pairUri, 0)); // ECC L fallback
        } catch {
          return `<div class="muted small">Pairing URI too long to render a QR code — use the copyable code below.</div>`;
        }
      }
    })();
    return `
      <div class="pair-result">
        <div class="pair-qr-wrap">${qr}</div>
        <div class="pair-result-body">
          <a class="btn primary" href="${escAttr(st.pairUri)}">📱 Open in Ratchet Android App</a>
          <div class="pair-code-row">
            <code class="pair-code mono" id="pair-code-text">${esc(st.code)}</code>
            <button type="button" class="btn ghost small" data-action="copy-pair-code">Copy</button>
          </div>
          <div class="muted small" id="pair-countdown">Expires in …</div>
          <div class="muted small">Scan the QR from <strong>Push Settings → Pair</strong> on another device, or copy the code into the Android app.</div>
        </div>
      </div>`;
  }
  return `
    <div class="muted small" style="margin-bottom:10px; line-height:1.5">
      Generate a single-use pairing code to link the Ratchet Android app (via UnifiedPush) to this account. The code expires after 5 minutes.
    </div>
    <div class="pair-form-row">
      <input type="text" id="pair-label-input" class="pair-label mono" placeholder="Device label (optional, e.g. Pixel 9)" spellcheck="false" autocomplete="off" />
      <button type="button" class="btn primary" data-action="generate-pair-code">Generate Pairing Code</button>
    </div>`;
}

async function generatePairCode() {
  const labelInput = $("#pair-label-input");
  const label = labelInput ? String(labelInput.value || "").trim() : "";
  const slot = $("#notif-pair-slot");
  if (slot) slot.innerHTML = `<div class="muted small"><span class="spinner"></span> Generating pairing code…</div>`;
  try {
    const res = await api("/api/push/pair-code", { method: "POST", body: label ? { label } : {} });
    notifPairState = {
      code: res.code || "",
      pairUri: res.pair_uri || "",
      expiresAt: Date.parse(res.expires_at) || 0,
      label,
      timer: notifPairState.timer,
    };
  } catch (e) {
    toast(e.message || String(e), "error");
  }
  const slotNow = $("#notif-pair-slot");
  if (slotNow) slotNow.innerHTML = renderPairSection();
  startPairCountdown();
}

function stopPairCountdown() {
  if (notifPairState.timer) {
    clearInterval(notifPairState.timer);
    notifPairState.timer = 0;
  }
}

function startPairCountdown() {
  stopPairCountdown();
  const el = $("#pair-countdown");
  if (!el) return;
  const tick = () => {
    const ms = (notifPairState.expiresAt || 0) - Date.now();
    if (ms <= 0) {
      el.textContent = "Pairing code expired — generate a new one.";
      stopPairCountdown();
      return;
    }
    const s = Math.ceil(ms / 1000);
    const mm = Math.floor(s / 60);
    const ss = s % 60;
    el.textContent = `Expires in ${mm}:${String(ss).padStart(2, "0")}`;
  };
  tick();
  notifPairState.timer = setInterval(tick, 1000);
}

function renderDevicesList(devices) {
  if (!devices.length) {
    return `<div class="muted small">No paired devices yet. Pair the Android app above to receive push notifications.</div>`;
  }
  return `<div class="list">${devices
    .map((d) => {
      const active = d.status === "active";
      const lastSent = d.last_sent_at ? fmtDate(d.last_sent_at) : "Never";
      return `
      <div class="list-item">
        <div class="grow">
          <div class="title">${esc(d.label || "Unnamed device")} <span class="pill ${active ? "active" : "idle"}">${active ? "Active" : "Expired"}</span></div>
          <div class="sub">Last sent ${esc(lastSent)}${d.last_error ? ` · <span style="color:var(--red)">${esc(d.last_error)}</span>` : ""}</div>
        </div>
        <button type="button" class="btn small ghost" data-action="send-test-push" data-device-id="${escAttr(d.id)}">Send Test</button>
        <button type="button" class="btn small danger" data-action="remove-push-device" data-device-id="${escAttr(d.id)}">Remove</button>
      </div>`;
    })
    .join("")}</div>`;
}

function renderNotificationPrefsForm(prefs) {
  const p = prefs || {};
  const enabled = p.enabled !== false;
  const repliesMode = p.replies_mode || "unfocused";
  const alwaysPush = p.always_push_alerts !== false;
  const redact = p.redact_encrypted_pods !== false;
  const muted = new Set(Array.isArray(p.muted_bot_ids) ? p.muted_bot_ids.map(String) : []);
  const bots = state.pods.flatMap((pod) => (isPodLocked(pod) ? [] : activePodBots(pod).map((b) => ({ id: b.id, name: b.display_name || b.name, pod: pod.display_name || pod.slug }))));
  const muteRows = bots.length
    ? `<div class="notif-mute-list">${bots
        .map(
          (b) => `<label class="check-row"><input type="checkbox" name="muted_bot_ids" value="${escAttr(b.id)}" ${muted.has(b.id) ? "checked" : ""} /><span><span class="name">${esc(b.name)}</span> <span class="desc">${esc(b.pod)}</span></span></label>`
        )
        .join("")}</div>`
    : `<div class="muted small">Unlock encrypted Pods to mute notifications for their bots.</div>`;
  return `
    <form data-form="notification-prefs">
      <label class="toggle">
        <input type="checkbox" name="enabled" ${enabled ? "checked" : ""} />
        <span class="track" aria-hidden="true"></span>
        <span><span class="label">Enable push notifications</span><span class="sub" style="display:block">Deliver replies and alerts to your paired Android app.</span></span>
      </label>
      <div class="field" style="margin-top:14px">
        <label for="notif-replies-mode">Reply notifications</label>
        <select id="notif-replies-mode" name="replies_mode">
          <option value="unfocused" ${repliesMode === "unfocused" ? "selected" : ""}>When not viewing the bot</option>
          <option value="async_only" ${repliesMode === "async_only" ? "selected" : ""}>Async wakes only (webhook/cron/peer/exit)</option>
          <option value="off" ${repliesMode === "off" ? "selected" : ""}>Off</option>
        </select>
        <div class="hint">Choose when a final assistant reply should push to your device.</div>
      </div>
      <label class="toggle" style="margin-top:4px">
        <input type="checkbox" name="always_push_alerts" ${alwaysPush ? "checked" : ""} />
        <span class="track" aria-hidden="true"></span>
        <span><span class="label">Always push critical alerts</span><span class="sub" style="display:block">Send secret-exposure and interview alerts even when another tab is focused.</span></span>
      </label>
      <label class="toggle" style="margin-top:8px">
        <input type="checkbox" name="redact_encrypted_pods" ${redact ? "checked" : ""} />
        <span class="track" aria-hidden="true"></span>
        <span><span class="label">Redact encrypted Pods</span><span class="sub" style="display:block">Never include Pod/bot names or message text in notifications for encrypted Pods.</span></span>
      </label>
      <div style="margin-top:14px">
        <div class="small muted" style="margin-bottom:6px; font-weight:700; text-transform:uppercase; letter-spacing:0.3px">Muted bots</div>
        ${muteRows}
      </div>
      <div style="display:flex; justify-content:flex-end; gap:8px; margin-top:16px">
        <button type="button" class="btn ghost" data-action="close-modal">Cancel</button>
        <button type="submit" class="btn primary">Save Preferences</button>
      </div>
    </form>`;
}

async function saveNotificationPrefs(form) {
  const fd = new FormData(form);
  const muted = [...new Set(fd.getAll("muted_bot_ids").map(String))];
  const body = {
    enabled: fd.get("enabled") === "on",
    replies_mode: String(fd.get("replies_mode") || "unfocused"),
    always_push_alerts: fd.get("always_push_alerts") === "on",
    redact_encrypted_pods: fd.get("redact_encrypted_pods") === "on",
    muted_bot_ids: muted,
  };
  const btn = form.querySelector('button[type="submit"]');
  if (btn) btn.disabled = true;
  try {
    await api("/api/account/notifications", { method: "PUT", body });
    toast("Notification preferences saved", "ok");
    closeModal();
  } catch (e) {
    toast(e.message || String(e), "error");
  } finally {
    if (btn) btn.disabled = false;
  }
}

async function sendTestPush(deviceId) {
  try {
    await api(`/api/push/devices/${encodeURIComponent(deviceId)}/test`, { method: "POST" });
    toast("Test push sent", "ok");
  } catch (e) {
    toast(e.message || String(e), "error");
  }
}

async function removePushDevice(deviceId) {
  if (!confirm("Remove this paired device? It will stop receiving push notifications immediately.")) return;
  try {
    await api(`/api/push/devices/${encodeURIComponent(deviceId)}`, { method: "DELETE" });
    toast("Device removed", "ok");
    const slot = $("#notif-devices-slot");
    if (slot) {
      const d = await api("/api/push/devices");
      slot.innerHTML = renderDevicesList(Array.isArray(d && d.devices) ? d.devices : []);
    }
  } catch (e) {
    toast(e.message || String(e), "error");
  }
}

// ---------------------------------------------------------------------------
// SSH Access (ProxyCommand) modal
// ---------------------------------------------------------------------------

const SSH_SSHCONFIG_SNIPPET = `Host *.ratchet
  User ratchet
  ProxyCommand ratchet ssh-proxy %h
  ControlMaster auto
  ControlPath ~/.ssh/cm-ratchet-%r@%h:%p
  ControlPersist 5m
  ServerAliveInterval 30`;

let sshPairState = { code: "", serverUrl: "", expiresAt: 0, label: "", timer: 0 };

async function openSSHAccessModal() {
  openModal("SSH Access · Workstations & Keys", `<div class="muted small"><span class="spinner"></span> Loading…</div>`, {
    wide: true,
    onMount: (root) => reloadSSHAccessBody(root),
  });
}

async function reloadSSHAccessBody(root) {
  const bodyEl = (root || $("#modal-root")).querySelector(".modal-body");
  if (!bodyEl) return;
  try {
    const [clientsRes, keysRes] = await Promise.all([api("/api/ssh/clients"), api("/api/ssh/keys")]);
    const clients = Array.isArray(clientsRes && clientsRes.clients) ? clientsRes.clients : [];
    const keys = Array.isArray(keysRes && keysRes.keys) ? keysRes.keys : [];
    bodyEl.innerHTML = renderSSHAccessBody(clients, keys);
    startSSHPairCountdown();
  } catch (e) {
    bodyEl.innerHTML = `<div class="ws-error">${esc(e.message || String(e))}</div>`;
  }
}

function sshCopyBlock(lang, source) {
  return `<div class="code-block"><div class="code-block-head"><span class="code-lang">${esc(lang || "code")}</span><button type="button" class="code-copy" data-action="copy-code" title="Copy code">Copy</button></div><pre><code>${esc(source)}</code></pre></div>`;
}

function renderSSHRequirements() {
  return `
    <section class="notif-section">
      <h3 class="notif-h">Requirements</h3>
      <ul class="ssh-req-list">
        <li><strong>Workstation:</strong> OpenSSH (<code>ssh</code>), the <code>ratchet</code> CLI binary on <code>PATH</code>, and an SSH keypair (e.g. <code>~/.ssh/id_ed25519</code>).</li>
        <li><strong>Encrypted Pods:</strong> your enrolled USB FIDO2 security key — touch-only CTAP2 over <code>/dev/hidraw*</code> on Linux, with automatic fallback to <code>fido2-assert</code> or the browser <code>?unlock=&lt;slug&gt;</code> link when no USB key is attached. Optional <code>notify-send</code> for desktop touch notifications.</li>
        <li><strong>Per-Pod opt-in:</strong> enable <strong>Enable SSH Access (ProxyCommand)</strong> in each Pod's <strong>Pod Settings → Access</strong> (and ensure the sandbox image includes <code>openssh-server</code> via <code>just sandbox-image</code>).</li>
      </ul>
    </section>`;
}

function renderSSHSetupGuide() {
  const origin = window.location.origin || "";
  const sp = selectedPod();
  const hostSlug = sp && sp.slug ? sp.slug : "<pod-slug>";
  const exampleHost = `${hostSlug}.ratchet`;
  return `
    <section class="notif-section">
      <h3 class="notif-h">🧭 Install &amp; Configure</h3>
      <ol class="ssh-steps">
        <li>
          <div class="ssh-step-title"><span class="ssh-step-num">1</span>Install the <code>ratchet</code> binary</div>
          <div class="small muted" style="margin:0 0 8px 2px">Zero C dependencies · <code>CGO_ENABLED=0</code> static binary.</div>
          ${sshCopyBlock("shell", "CGO_ENABLED=0 go install github.com/EnigmaCurry/ratchet/cmd/ratchet@latest")}
          <div class="small muted" style="margin-top:6px">Ensure <code>$(go env GOPATH)/bin</code> (typically <code>~/go/bin</code>) is on <code>PATH</code>, or from a local repo clone: <code>CGO_ENABLED=0 go build -o ~/.local/bin/ratchet ./cmd/ratchet</code></div>
        </li>
        <li>
          <div class="ssh-step-title"><span class="ssh-step-num">2</span>Pair your workstation</div>
          <div class="small muted" style="margin:0 0 8px 2px">Click <strong>Generate Pair Code</strong> below, then run:</div>
          ${sshCopyBlock("shell", `ratchet ssh-login ${origin} --code <pair-code>`)}
          <div class="small muted" style="margin-top:6px">Automatically registers <code>~/.ssh/id_ed25519.pub</code> unless <code>--no-pubkey</code> is passed; stores <code>~/.config/ratchet/ssh.json</code> (mode <code>0600</code>).</div>
        </li>
        <li>
          <div class="ssh-step-title"><span class="ssh-step-num">3</span>Configure OpenSSH (<code>~/.ssh/config</code>)</div>
          <div class="small muted" style="margin:0 0 8px 2px">Append the generated stanza to your SSH client config:</div>
          ${sshCopyBlock("shell", "ratchet ssh-config >> ~/.ssh/config")}
          <details class="ssh-config-details" style="margin-top:6px">
            <summary>Show the exact ~/.ssh/config snippet</summary>
            <div style="margin-top:8px">${sshCopyBlock("sshconfig", SSH_SSHCONFIG_SNIPPET)}</div>
          </details>
        </li>
        <li>
          <div class="ssh-step-title"><span class="ssh-step-num">4</span>Enable on a Pod &amp; Connect</div>
          <div class="small muted" style="margin:0 0 8px 2px">Turn on <strong>Enable SSH Access</strong> in <strong>Pod Settings → Access</strong>, then connect via:</div>
          ${sshCopyBlock("shell", `ssh ${exampleHost}
sftp ${exampleHost}
zed ssh://${exampleHost}/workspace
# Emacs TRAMP:
/ssh:${exampleHost}:/workspace/`)}
        </li>
      </ol>
    </section>`;
}

function renderSSHAccessBody(clients, keys) {
  return `
    ${renderSSHRequirements()}
    ${renderSSHSetupGuide()}
    <section class="notif-section">
      <h3 class="notif-h">🖥 Paired Workstations &amp; Setup</h3>
      <div id="ssh-pair-slot">${renderSSHPairSection()}</div>
      <div style="margin-top:14px">
        <div class="small muted" style="margin-bottom:6px; font-weight:700; text-transform:uppercase; letter-spacing:0.3px">Paired workstations</div>
        <div id="ssh-clients-slot">${renderSSHClientsList(clients)}</div>
      </div>
    </section>
    <section class="notif-section">
      <h3 class="notif-h">🔑 SSH Public Keys</h3>
      <div id="ssh-keys-slot">${renderSSHKeysList(keys)}</div>
      ${renderSSHKeyAddForm()}
    </section>`;
}

function renderSSHPairSection() {
  const st = sshPairState;
  if (st.code) {
    const cli = `ratchet ssh-login ${st.serverUrl} --code ${st.code}`;
    return `
      <div class="pair-result-body">
        <div class="pair-code-row">
          <code class="pair-code mono" id="ssh-pair-code-text">${esc(st.code)}</code>
          <button type="button" class="btn ghost small" data-action="copy-ssh-pair-code">Copy</button>
        </div>
        <div class="muted small" id="ssh-pair-countdown">Expires in …</div>
        <div style="width:100%; margin-top:4px">
          <div class="small muted" style="margin-bottom:6px">Run this once on the workstation, then append the snippet below to <code>~/.ssh/config</code>:</div>
          ${sshCopyBlock("shell", cli)}
        </div>
        <details class="ssh-config-details" style="width:100%">
          <summary>~/.ssh/config snippet</summary>
          <div style="margin-top:8px">${sshCopyBlock("sshconfig", SSH_SSHCONFIG_SNIPPET)}</div>
        </details>
      </div>`;
  }
  return `
    <div class="muted small" style="margin-bottom:10px; line-height:1.5">
      Generate a 5-minute single-use pairing code to link this workstation via <code>ratchet ssh-login</code>. Each paired workstation gets its own revocable credential — never your admin API token.
    </div>
    <div class="pair-form-row">
      <input type="text" id="ssh-pair-label-input" class="pair-label mono" placeholder="Workstation label (optional, e.g. MacBook Pro)" spellcheck="false" autocomplete="off" />
      <button type="button" class="btn primary" data-action="generate-ssh-pair-code">Generate Pair Code</button>
    </div>`;
}

function renderSSHClientsList(clients) {
  if (!clients.length) {
    return `<div class="muted small">No paired workstations yet. Generate a pair code above to connect your first workstation.</div>`;
  }
  return `<div class="list">${clients
    .map((c) => {
      const active = c.status === "active";
      const lastUsed = c.last_used_at ? fmtDate(c.last_used_at) : "Never";
      const created = c.created_at ? fmtDate(c.created_at) : "";
      return `
      <div class="list-item">
        <div class="grow">
          <div class="title">${esc(c.name || "Workstation")} <span class="pill ${active ? "active" : "idle"}">${active ? "Active" : esc(c.status || "Inactive")}</span></div>
          <div class="sub">Last used ${esc(lastUsed)}${created ? ` · Added ${esc(created)}` : ""}</div>
        </div>
        <button type="button" class="btn small danger" data-action="revoke-ssh-client" data-client-id="${escAttr(c.id)}">Revoke</button>
      </div>`;
    })
    .join("")}</div>`;
}

function fmtSSHFingerprint(fp) {
  const s = String(fp || "").trim();
  if (!s) return "";
  return /^SHA256:/i.test(s) ? s : `SHA256:${s}`;
}

function renderSSHKeysList(keys) {
  if (!keys.length) {
    return `<div class="muted small">No SSH public keys enrolled yet. Add one below to authenticate into Pods with your OpenSSH private key.</div>`;
  }
  return `<div class="list">${keys
    .map((k) => {
      const created = k.created_at ? fmtDate(k.created_at) : "";
      return `
      <div class="list-item">
        <div class="grow">
          <div class="title">${esc(k.name || "SSH Key")}</div>
          <div class="sub mono">${esc(fmtSSHFingerprint(k.fingerprint))}</div>
          ${created ? `<div class="sub">Added ${esc(created)}</div>` : ""}
        </div>
        <button type="button" class="btn small danger" data-action="delete-ssh-key" data-key-id="${escAttr(k.id)}">Delete</button>
      </div>`;
    })
    .join("")}</div>`;
}

function renderSSHKeyAddForm() {
  return `
    <form data-form="ssh-add-key" style="margin-top:14px">
      <div class="small muted" style="margin-bottom:8px; font-weight:700; text-transform:uppercase; letter-spacing:0.3px">Add SSH Key</div>
      ${field("Key name", `<input type="text" name="name" placeholder="e.g. MacBook Pro" spellcheck="false" autocomplete="off" />`)}
      ${field(
        "Public key",
        `<textarea name="public_key" rows="3" class="mono" placeholder="ssh-ed25519 AAAA… comment" spellcheck="false" autocomplete="off"></textarea>`,
        "Paste the single-line contents of ~/.ssh/id_ed25519.pub"
      )}
      <div class="ssh-key-form-error fido-meta-error" hidden></div>
      <div style="display:flex; justify-content:flex-end; gap:8px; margin-top:4px">
        <button type="submit" class="btn primary">Add SSH Key</button>
      </div>
    </form>`;
}

async function generateSSHPairCode() {
  const labelInput = $("#ssh-pair-label-input");
  const label = labelInput ? String(labelInput.value || "").trim() : "";
  const slot = $("#ssh-pair-slot");
  if (slot) slot.innerHTML = `<div class="muted small"><span class="spinner"></span> Generating pair code…</div>`;
  try {
    const res = await api("/api/ssh/pair-code", { method: "POST", body: label ? { label } : {} });
    sshPairState = {
      code: res.code || "",
      serverUrl: res.server_url || "",
      expiresAt: Date.parse(res.expires_at) || 0,
      label,
      timer: sshPairState.timer,
    };
  } catch (e) {
    toast(e.message || String(e), "error");
  }
  const slotNow = $("#ssh-pair-slot");
  if (slotNow) slotNow.innerHTML = renderSSHPairSection();
  startSSHPairCountdown();
}

function stopSSHPairCountdown() {
  if (sshPairState.timer) {
    clearInterval(sshPairState.timer);
    sshPairState.timer = 0;
  }
}

function startSSHPairCountdown() {
  stopSSHPairCountdown();
  const el = $("#ssh-pair-countdown");
  if (!el) return;
  const tick = () => {
    const ms = (sshPairState.expiresAt || 0) - Date.now();
    if (ms <= 0) {
      el.textContent = "Pair code expired — generate a new one.";
      stopSSHPairCountdown();
      return;
    }
    const s = Math.ceil(ms / 1000);
    const mm = Math.floor(s / 60);
    const ss = s % 60;
    el.textContent = `Expires in ${mm}:${String(ss).padStart(2, "0")}`;
  };
  tick();
  sshPairState.timer = setInterval(tick, 1000);
}

async function revokeSSHClient(clientId) {
  if (!clientId) return;
  if (!confirm("Revoke this workstation? Its active SSH sessions will be terminated immediately.")) return;
  try {
    await api(`/api/ssh/clients/${encodeURIComponent(clientId)}`, { method: "DELETE" });
    toast("Workstation revoked", "ok");
    await reloadSSHAccessBody($("#modal-root"));
  } catch (e) {
    toast(e.message || String(e), "error");
  }
}

async function deleteSSHKey(keyId) {
  if (!keyId) return;
  if (!confirm("Delete this SSH public key? You will no longer be able to authenticate into Pods with its private key.")) return;
  try {
    await api(`/api/ssh/keys/${encodeURIComponent(keyId)}`, { method: "DELETE" });
    toast("SSH key deleted", "ok");
    await reloadSSHAccessBody($("#modal-root"));
  } catch (e) {
    toast(e.message || String(e), "error");
  }
}

async function addSSHKey(form) {
  const fd = new FormData(form);
  const name = String(fd.get("name") || "").trim();
  const publicKey = String(fd.get("public_key") || "").trim();
  const errEl = form.querySelector(".ssh-key-form-error");
  const setError = (msg) => {
    if (!errEl) return;
    if (msg) {
      errEl.textContent = msg;
      errEl.hidden = false;
    } else {
      errEl.textContent = "";
      errEl.hidden = true;
    }
  };
  setError("");
  if (!name) {
    setError("Please enter a name for this key.");
    return;
  }
  if (!publicKey) {
    setError("Please paste your SSH public key.");
    return;
  }
  const btn = form.querySelector('button[type="submit"]');
  if (btn) btn.disabled = true;
  try {
    await api("/api/ssh/keys", { method: "POST", body: { name, public_key: publicKey } });
    toast("SSH public key enrolled", "ok");
    await reloadSSHAccessBody($("#modal-root"));
  } catch (e) {
    setError(e.message || String(e));
  } finally {
    if (btn) btn.disabled = false;
  }
}

const DEFAULT_TTS_PRONUNCIATIONS = [
  { term: "doctl", spoken: "Doe cuttle" },
  { term: "d.rymcg.tech", spoken: "D dot rye mik Jee dot tech" },
];
let cachedTtsPronunciationDefaults = DEFAULT_TTS_PRONUNCIATIONS;

function renderTtsPronunciationRow(rule = {}) {
  const ttsOn = ttsServerEnabled();
  return `
    <div class="tts-pron-row">
      <input type="text" name="pron_term" class="tts-pron-term mono" value="${escAttr(rule.term || "")}" placeholder="doctl" spellcheck="false" autocomplete="off" aria-label="Term or word" />
      <span class="tts-pron-eq" aria-hidden="true">=</span>
      <input type="text" name="pron_spoken" class="tts-pron-spoken" value="${escAttr(rule.spoken || "")}" placeholder="Doe cuttle" spellcheck="false" autocomplete="off" aria-label="Phonetic pronunciation" />
      <button type="button" class="btn small ghost tts-pron-play" data-action="preview-tts-pron-row" ${!ttsOn ? `disabled title="Phonon TTS is not configured on the server"` : `title="Hear this phonetic pronunciation"`} aria-label="Preview pronunciation">▶</button>
      <button type="button" class="icon-btn tts-pron-remove" data-action="remove-tts-pron-row" title="Remove rule" aria-label="Remove rule">×</button>
    </div>`;
}

function syncTtsPronunciationEmptyState() {
  const host = $("#tts-pron-rows");
  const empty = $("#tts-pron-empty");
  const head = $("#tts-pron-head");
  if (!host) return;
  const hasRows = host.querySelectorAll(".tts-pron-row").length > 0;
  if (empty) empty.hidden = hasRows;
  if (head) head.hidden = !hasRows;
}

async function openTtsPronunciationsModal() {
  openModal("Global TTS Pronunciation Guide", `<div class="muted small"><span class="spinner"></span> Loading pronunciation guide…</div>`);
  const mb = $("#modal-root .modal-body");
  if (!mb) return;
  try {
    const res = await api("/api/account/tts-pronunciations");
    const rules = Array.isArray(res && res.rules) ? res.rules : DEFAULT_TTS_PRONUNCIATIONS;
    if (Array.isArray(res && res.defaults) && res.defaults.length > 0) {
      cachedTtsPronunciationDefaults = res.defaults;
    }
    mb.innerHTML = `
      <form data-form="tts-pronunciations" id="tts-pronunciations-form">
        <div class="muted small" style="margin-bottom:12px">
          Global phonetic replacements applied before Phonon synthesizes spoken summaries across all Pods and Bots. Matching is case-insensitive on whole words and domain boundaries. Remove any rule you don't want, or add your own.
        </div>
        <div class="tts-pron-head" id="tts-pron-head" ${rules.length ? "" : "hidden"}>
          <span>Term / Domain</span>
          <span></span>
          <span>Phonetic Pronunciation</span>
          <span></span>
          <span></span>
        </div>
        <div class="tts-pron-rows" id="tts-pron-rows">${rules.map((r) => renderTtsPronunciationRow(r)).join("")}</div>
        <div class="tts-pron-empty muted small" id="tts-pron-empty" ${rules.length ? "hidden" : ""}>No pronunciation rules configured. Click <strong>+ Add Rule</strong> to add one, or <strong>Save Guide</strong> to keep the guide empty.</div>
        <div class="tts-pron-footer">
          <div style="display:flex; gap:8px; flex-wrap:wrap">
            <button type="button" class="btn small" data-action="add-tts-pron-row">+ Add Rule</button>
            <button type="button" class="btn small ghost" data-action="reset-tts-pron-defaults">↺ Restore Defaults</button>
          </div>
          <button type="submit" class="btn primary">Save Guide</button>
        </div>
      </form>`;
  } catch (e) {
    mb.innerHTML = `<div class="muted small">${esc(e.message || String(e))}</div>`;
  }
}

async function saveTtsPronunciations(form) {
  const rows = [...form.querySelectorAll(".tts-pron-row")];
  const rules = [];
  for (const row of rows) {
    const termInp = row.querySelector('[name="pron_term"]');
    const spokenInp = row.querySelector('[name="pron_spoken"]');
    const term = String((termInp && termInp.value) || "").trim();
    const spoken = String((spokenInp && spokenInp.value) || "").trim();
    if (!term && !spoken) continue;
    if (!term || !spoken) {
      toast("Fill in both the term and its phonetic pronunciation (or remove the row)", "error");
      if (!term && termInp) termInp.focus();
      else if (!spoken && spokenInp) spokenInp.focus();
      return;
    }
    rules.push({ term, spoken });
  }
  const submitBtn = form.querySelector('button[type="submit"]');
  if (submitBtn) submitBtn.disabled = true;
  try {
    await api("/api/account/tts-pronunciations", { method: "PUT", body: { rules } });
    toast("TTS pronunciation guide saved", "ok");
    closeModal();
  } catch (e) {
    toast(e.message || String(e), "error");
  } finally {
    if (submitBtn) submitBtn.disabled = false;
  }
}

async function handleFormSubmit(form) {
  const kind = form.dataset.form;
  if (kind === "pod") return savePod(form);
  if (kind === "bot") return saveBot(form);
  if (kind === "task-create") return saveNewTask(form);
  if (kind === "task-rename") return saveRenameTask(form);
  if (kind === "task-close") return saveCloseTask(form);
  if (kind === "webhook") return createWebhook(form);
  if (kind === "install-skill") return installSkill(form);
  if (kind === "register-webauthn") return handleRegisterWebAuthnForm(form);
  if (kind === "unlock-pod-recovery") return submitUnlockPodRecovery(form);
  if (kind === "account-image-settings") return saveAccountImageSettings(form);
  if (kind === "tts-pronunciations") return saveTtsPronunciations(form);
  if (kind === "notification-prefs") return saveNotificationPrefs(form);
  if (kind === "ssh-add-key") return addSSHKey(form);
  if (kind === "account-profile") return saveAccountProfile(form);
  if (kind === "admin-create-invite") return createAdminInvite(form);
  if (kind === "admin-edit-user") return saveAdminEditUser(form);
}

// ---------------------------------------------------------------------------
// Logs
// ---------------------------------------------------------------------------

function renderLogItems() {
  if (!state.logs.length) return `<div class="muted small" style="padding:16px 4px; text-align:center">No errors or warnings recorded.</div>`;
  return `<div class="list">${state.logs
    .map((l) => {
      const scope = [l.pod_slug, l.bot_name].filter(Boolean).join("/");
      const lvlCls = l.level === "error" ? "error" : l.level === "warn" ? "proc" : "system";
      return `
        <div class="log-item ${escAttr(l.level || "error")}">
          <div class="log-head">
            <span class="event-badge ${lvlCls}">${esc((l.level || "error").toUpperCase())}</span>
            <span class="mono small">${esc(l.source || "system")}</span>
            ${scope ? `<span class="badge">${esc(scope)}</span>` : ""}
            <span class="muted small" style="margin-left:auto">${esc(fmtDate(l.time))}</span>
          </div>
          <div class="log-msg">${esc(l.message || "")}</div>
          ${l.details ? `<pre class="log-details">${esc(l.details)}</pre>` : ""}
        </div>`;
    })
    .join("")}</div>`;
}

async function refreshLogs() {
  try {
    const list = await api("/api/logs");
    if (Array.isArray(list)) {
      state.logs = list;
      if ($("#logs-modal-list")) markAllErrorLogsRead();
      renderHeader();
    }
  } catch {
    /* ignore */
  }
}

async function openLogsModal() {
  markAllErrorLogsRead();
  renderHeader();
  await refreshLogs();
  markAllErrorLogsRead();
  renderHeader();
  const body = `
    <div style="display:flex; align-items:center; justify-content:space-between; margin-bottom:12px">
      <div class="muted small">Recent Control Plane, LLM, Sandbox, and Tool diagnostics (live via SSE).</div>
      <div style="display:flex; gap:8px">
        <button type="button" class="btn small" data-action="refresh-logs">Refresh</button>
        <button type="button" class="btn small danger" data-action="clear-logs">Clear Logs</button>
      </div>
    </div>
    <div id="logs-modal-list">${renderLogItems()}</div>`;
  openModal("System & Error Logs", body, { wide: true });
}

async function clearLogs() {
  try {
    await api("/api/logs", { method: "DELETE" });
    state.logs = [];
    state.unreadErrors = 0;
    renderHeader();
    const listEl = $("#logs-modal-list");
    if (listEl) listEl.innerHTML = renderLogItems();
    toast("Logs cleared", "ok");
  } catch (err) {
    toast(err.message, "error");
  }
}

// ---------------------------------------------------------------------------
// Workspace File Browser & Viewer (/workspace pane)
// ---------------------------------------------------------------------------

const WS_DRAG_MIME = "application/x-ratchet-workspace-path";
let activeWsPathDrag = null; // { path, refPath, isDir, podId } while dragging

const WORKSPACE_AUTOREFRESH_DEBOUNCE_MS = 300;
const WS_VIEWER_SCROLL_SEL = ".ws-viewer-scroll, .ws-md-wrap, .ws-image-stage, .ws-svg-preview, .ws-dir-gallery-scroll";

function isDemoMode() {
  if (typeof window !== "undefined" && window.RatchetDemo) return true;
  try {
    return new URLSearchParams(window.location.search).has("demo");
  } catch {
    return false;
  }
}

function fastStringHash(s) {
  let h = 2166136261;
  const str = String(s || "");
  for (let i = 0; i < str.length; i++) {
    h ^= str.charCodeAt(i);
    h = Math.imul(h, 16777619);
  }
  return (h >>> 0).toString(36);
}

// Sidebar pod/bot reorder drag state (see wireSidebarReorder).
const POD_DRAG_MIME = "application/x-ratchet-pod-drag";
const BOT_DRAG_MIME = "application/x-ratchet-bot-drag";
let activeSidebarDrag = null; // { kind: "pod", podId } | { kind: "bot", botId, podId }
let lastPointerDownInIconBtn = false;

function getWsState(podId) {
  if (!state.workspaceByPod.has(podId)) {
    state.workspaceByPod.set(podId, {
      dirEntries: new Map(), // dirPath -> WorkspaceEntry[]
      openDirs: new Set(loadPersistedOpenDirsForPod(podId)), // Set<string>
      loadingDirs: new Set(), // in-flight folder fetches
      dirErrors: new Map(), // dirPath -> error message
      dirPath: "", // active directory gallery in the viewer (mutually exclusive with filePath)
      filePath: "", // "" = tree-only quickbar; non-empty = active file in viewer
      file: null,
      fileLoading: false,
      fileError: "",
      fileDeleted: false, // true when open filePath disappeared on disk (404)
      fileCacheBust: 0, // bumped when file loads or mutates on disk (busts image/media URLs)
      _openFileModTime: "", // last seen WorkspaceEntry.mod_time for open filePath
      editorDirty: false, // dirty flag if an inline editor has unsaved edits
      dirtyNoticeSig: "", // deduplicates disk-change warnings while editor is dirty
      mdView: "rendered",
      startLine: 0,
      endLine: 0,
      anchor: "",
      _needsTargetScroll: false,
      _loadReqId: 0,
      showTreeInCompactViewer: false,
      hydratedTree: false,
      hydratingTree: false,
      locked: false,
      rootError: "",
      pendingTarget: null,
      _revealPath: null,
      uploadStatus: null, // { active, text } while a drag-in/upload is running
      autoRefreshTimer: 0,
      autoRefreshWildcard: false,
      autoRefreshPaths: new Set(),
      autoRefreshing: false,
      gallerySort: storageGet("ratchet.wsGallerySort") || "name",
      galleryOrder: storageGet("ratchet.wsGalleryOrder") || "asc",
      galleryZoom: clampWorkspaceGalleryZoom(parseInt(storageGet("ratchet.wsGalleryZoom"), 10) || 168),
    });
  }
  return state.workspaceByPod.get(podId);
}

function cancelWorkspaceAutoRefresh(ws) {
  if (!ws) return;
  if (ws.autoRefreshTimer) {
    clearTimeout(ws.autoRefreshTimer);
    ws.autoRefreshTimer = 0;
  }
  ws.autoRefreshWildcard = false;
  if (ws.autoRefreshPaths) ws.autoRefreshPaths.clear();
}

function clampWorkspaceGalleryZoom(n) {
  const v = parseInt(n, 10);
  if (!Number.isFinite(v)) return 168;
  return Math.min(340, Math.max(96, v));
}

function persistWorkspaceGalleryPrefs(ws) {
  storageSet("ratchet.wsGallerySort", ws.gallerySort || "name");
  storageSet("ratchet.wsGalleryOrder", ws.galleryOrder || "asc");
  storageSet("ratchet.wsGalleryZoom", String(clampWorkspaceGalleryZoom(ws.galleryZoom)));
}

function hasWorkspaceViewerOpen(ws) {
  return Boolean(ws && ((ws.filePath && (ws.file || ws.fileLoading || ws.fileError || ws.fileDeleted)) || ws.dirPath));
}

// Directory that contains `p` (used for ancestor expansion and relative links).
function parentDir(p) {
  let s = String(p || "/workspace").replace(/\/+$/, "");
  if (s === "" || s === "/workspace") return "/workspace";
  const i = s.lastIndexOf("/");
  if (i <= 0) return "/workspace";
  return s.slice(0, i);
}

// ---- Sticky expanded folders (localStorage) --------------------------------
const WORKSPACE_OPEN_DIRS_KEY = "ratchet.workspaceOpenDirs";
const WORKSPACE_OPEN_DIRS_MAX = 200;

function normalizeWorkspaceDirPath(p) {
  let s = String(p || "").trim().replace(/\/+/g, "/");
  if (!s || s === "/") return "/workspace";
  if (!s.startsWith("/")) s = "/" + s;
  const out = [];
  for (const seg of s.split("/")) {
    if (!seg || seg === ".") continue;
    if (seg === "..") out.pop();
    else out.push(seg);
  }
  const path = "/" + out.join("/");
  if (path === "/workspace") return path;
  return path.startsWith("/workspace/") ? path : "/workspace";
}

function loadPersistedOpenDirsMap() {
  const raw = storageGet(WORKSPACE_OPEN_DIRS_KEY);
  const map = {};
  if (!raw) return map;
  try {
    const obj = JSON.parse(raw);
    if (obj && typeof obj === "object" && !Array.isArray(obj)) {
      for (const [k, v] of Object.entries(obj)) {
        if (Array.isArray(v)) map[k] = v.map((s) => String(s));
      }
    }
  } catch {
    /* malformed value: ignore */
  }
  return map;
}

function loadPersistedOpenDirsForPod(podId) {
  const arr = loadPersistedOpenDirsMap()[podId] || [];
  const out = new Set();
  for (const p of arr) {
    const n = normalizeWorkspaceDirPath(p);
    if (n && n !== "/workspace" && n.startsWith("/workspace/")) out.add(n);
  }
  return [...out];
}

function persistOpenDirsForPod(podId, openSet) {
  const map = loadPersistedOpenDirsMap();
  const arr = [...openSet]
    .map(normalizeWorkspaceDirPath)
    .filter((p) => p && p !== "/workspace" && p.startsWith("/workspace/"))
    .sort()
    .slice(0, WORKSPACE_OPEN_DIRS_MAX);
  map[podId] = arr;
  storageSet(WORKSPACE_OPEN_DIRS_KEY, JSON.stringify(map));
}

// Remove `dirPath` and any of its descendants from the expanded set (a folder
// that was deleted since last session no longer has anything to expand).
function pruneOpenDir(ws, dirPath) {
  ws.openDirs.delete(dirPath);
  for (const p of [...ws.openDirs]) {
    if (p.startsWith(dirPath + "/")) ws.openDirs.delete(p);
  }
  ws.dirEntries.delete(dirPath);
  ws.dirErrors.delete(dirPath);
}

// Resolve a relative path against a workspace file's containing directory.
function resolveWorkspaceRelative(filePath, rel) {
  const relStr = String(rel || "").trim();
  if (!relStr) return "/workspace";
  if (relStr.startsWith("/")) return relStr;
  let pathPart = relStr;
  let suffix = "";
  const hashIdx = pathPart.indexOf("#");
  if (hashIdx >= 0) {
    suffix = pathPart.slice(hashIdx);
    pathPart = pathPart.slice(0, hashIdx);
  }
  const queryIdx = pathPart.indexOf("?");
  if (queryIdx >= 0) {
    suffix = pathPart.slice(queryIdx) + suffix;
    pathPart = pathPart.slice(0, queryIdx);
  }
  if (!pathPart) return String(filePath || "/workspace") + suffix;
  const dir = parentDir(filePath);
  const base = dir === "/workspace" ? [] : dir.replace(/^\/workspace\/?/, "").split("/").filter(Boolean);
  const out = [...base];
  for (const part of pathPart.split("/")) {
    if (part === "" || part === ".") continue;
    if (part === "..") out.pop();
    else out.push(part);
  }
  return "/workspace" + (out.length ? "/" + out.join("/") : "") + suffix;
}

function resolveWorkspaceAsset(src, filePath, pod) {
  const s = String(src || "").trim();
  if (!s) return s;
  if (/^(https?:|data:|\/)/i.test(s)) return s;
  const resolvedPath = resolveWorkspaceRelative(filePath, s).split(/[?#]/)[0];
  return `/api/pods/${encodeURIComponent(pod.id)}/files?path=${encodeURIComponent(resolvedPath)}`;
}

function resolveWorkspaceLink(href, filePath) {
  const s = String(href || "").trim();
  if (!s) return s;
  if (/^(https?:|data:|mailto:|#|\/)/i.test(s)) return s;
  return resolveWorkspaceRelative(filePath, s);
}

function rewriteWorkspaceFileAssets(root, file, pod) {
  if (!root || !file || !pod) return;
  for (const img of [...root.querySelectorAll("img")]) {
    const src = img.getAttribute("src") || "";
    if (!src) continue;
    const resolved = resolveWorkspaceAsset(src, file.path, pod);
    if (resolved !== src) img.setAttribute("src", resolved);
  }
  for (const a of [...root.querySelectorAll("a")]) {
    const href = a.getAttribute("href") || "";
    if (!href) continue;
    const resolved = resolveWorkspaceLink(href, file.path);
    if (resolved !== href) {
      a.setAttribute("href", resolved);
      a.removeAttribute("target");
      a.removeAttribute("rel");
    }
  }
}

function fileIcon(name) {
  const n = String(name || "").toLowerCase();
  if (n.endsWith(".md") || n.endsWith(".markdown")) return "📝";
  if (/\.(png|jpe?g|gif|webp|svg|bmp|avif|ico)$/.test(n)) return "🖼";
  if (/\.(sh|toml|ya?ml|json)$/.test(n)) return "⚙️";
  return "📄";
}

// Layout: side-by-side (and optional Files + Terminal split) on wide/medium,
// one-at-a-time selector on narrow. When the user prefers "split" on desktop
// and temporarily resizes below `canSplitWorkspace()`, fall back cleanly to a
// single pane without losing the saved "split" preference when widened again.
function activeWorkspaceView() {
  // "chat" | "files" | "terminal" | "preview" on narrow screens, otherwise
  // "hidden" | "files" | "terminal" | "split" | "preview".
  const view = isNarrowWorkspace() ? state.mobileActivePane : state.workspaceView;
  // A remembered Preview view on a server without Pod Preview shows Files.
  if (view === "preview" && !state.podPreviewEnabled) return "files";
  if (!isNarrowWorkspace() && view === "split" && !canSplitWorkspace()) {
    return state.workspacePrimaryPane === "terminal" ? "terminal" : "files";
  }
  return view;
}

function isWorkspaceFilesVisible() {
  const v = activeWorkspaceView();
  return v === "files" || v === "split";
}

function isWorkspaceTerminalVisible() {
  const v = activeWorkspaceView();
  return v === "terminal" || v === "split";
}

function isWorkspaceSplitVisible() {
  return activeWorkspaceView() === "split";
}

// Build the stable DOM skeleton ONCE and never wipe it again, so xterm.js and
// its WebSocket survive Files/Terminal toggles, split orientation flips, and
// same-Pod bot switches.
function ensureWorkspacePaneDOM(pane) {
  if (pane.querySelector("#ws-top-switcher")) return;
  pane.innerHTML = `
    <div id="ws-top-switcher" class="ws-top-switcher"></div>
    <div id="ws-split-body" class="ws-split-body">
      <div id="ws-files-host" class="ws-files-host"></div>
      <div id="ws-split-resizer" class="ws-split-resizer" role="separator" aria-orientation="horizontal" aria-label="Resize Files and Terminal split" title="Drag to resize Files / Terminal split (double-click to reset 50/50)" hidden></div>
      <div id="ws-terminal-host" class="ws-terminal-host" hidden></div>
    </div>
    <div id="ws-pod-preview-host" class="ws-pod-preview-host" hidden></div>`;
}

function applyWorkspaceLayout() {
  const pane = $("#workspace-pane");
  const main = $("#main");
  const narrow = isNarrowWorkspace();
  const pod = selectedPod();
  const view = pod ? activeWorkspaceView() : "hidden";
  const showPane = Boolean(pod) && (narrow ? state.mobileActivePane !== "chat" : view !== "hidden");

  document.body.classList.toggle("ws-narrow", narrow);
  document.body.classList.toggle("ws-pane-open", showPane);

  if (pane) {
    ensureWorkspacePaneDOM(pane);
    pane.hidden = !showPane;
    if (pod) {
      const isSplit = view === "split";
      const isFiles = view === "files" || isSplit;
      const isTerminal = view === "terminal" || isSplit;
      const isPreview = view === "preview";
      const orient = effectiveSplitOrientation();
      pane.classList.toggle("mode-terminal", view === "terminal");
      pane.classList.toggle("mode-files", view === "files");
      pane.classList.toggle("mode-split", isSplit);
      pane.classList.toggle("mode-pod-preview", isPreview);
      pane.classList.toggle("split-horizontal", isSplit && orient === "horizontal");
      pane.classList.toggle("split-vertical", isSplit && orient === "vertical");
      const splitBody = pane.querySelector("#ws-split-body");
      const filesHost = pane.querySelector("#ws-files-host");
      const splitResizer = pane.querySelector("#ws-split-resizer");
      const termHost = pane.querySelector("#ws-terminal-host");
      // Hidden, never removed: the preview iframe keeps its page while the
      // owner looks at Files, the Terminal or the chat (unless an encrypted Pod locks).
      const previewHost = pane.querySelector("#ws-pod-preview-host");
      if (splitBody) splitBody.hidden = !showPane || isPreview;
      if (filesHost) filesHost.hidden = !showPane || !isFiles;
      if (splitResizer) {
        splitResizer.hidden = !showPane || !isSplit;
        splitResizer.setAttribute("aria-orientation", orient === "vertical" ? "vertical" : "horizontal");
      }
      if (termHost) termHost.hidden = !showPane || !isTerminal;
      if (previewHost) previewHost.hidden = !showPane || !isPreview;
      if (isFiles) applyWorkspacePaneClasses(pane, pod, getWsState(pod.id));
      else {
        pane.classList.remove("has-file", "tree-visible", "ws-files-compact");
        pane.dataset.breakpoint = workspaceBreakpoint();
      }
      const switcher = pane.querySelector("#ws-top-switcher");
      if (switcher) switcher.innerHTML = renderWsTopSwitcher(pod);
      // Reveal the terminal (fit + focus) once when it becomes visible; if it
      // was already visible (e.g. Files toggled on/off or split orientation
      // flipped), refit without stealing focus from the active control.
      if (termHost && isTerminal && showPane) {
        if (termHost.dataset.wasHidden === "1") focusActiveTerminal();
        else requestAnimationFrame(fitActiveTerminal);
      }
      if (termHost) termHost.dataset.wasHidden = termHost.hidden ? "1" : "0";
    }
    applyWorkspaceSplit(pane);
  }

  const resizer = $("#workspace-resizer");
  if (resizer) resizer.hidden = !showPane || narrow;

  if (main) {
    if (narrow) main.hidden = state.mobileActivePane !== "chat";
    else main.hidden = false;
  }
}

// Apply (or clear) a custom pixel width for #workspace-pane. When unset, inline
// width/flex are cleared so the CSS defaults (including Terminal's and Split's
// wider defaults) win.
function applyWorkspaceSplit(pane) {
  pane = pane || $("#workspace-pane");
  if (!pane) return;
  if (isNarrowWorkspace()) {
    pane.classList.remove("has-custom-split");
    pane.style.width = "";
    pane.style.flex = "";
    applyWorkspaceInnerSplit(pane);
    return;
  }
  const px = state.workspaceSplitPx;
  if (px === null) {
    pane.classList.remove("has-custom-split");
    pane.style.width = "";
    pane.style.flex = "";
    applyWorkspaceInnerSplit(pane);
    return;
  }
  const shell = document.querySelector(".shell");
  const shellWidth = shell ? shell.clientWidth : window.innerWidth || 0;
  const isSplit = pane.classList.contains("mode-split");
  const isSplitVertical = isSplit && pane.classList.contains("split-vertical");
  const hasSideBySideViewer =
    pane.classList.contains("mode-files") &&
    pane.classList.contains("has-file") &&
    pane.dataset.breakpoint === "wide";
  let minPx = 220;
  if (isSplitVertical) {
    minPx = WS_SPLIT_MIN_FILES_WIDTH_PX + WS_SPLIT_RESIZER_PX + WS_SPLIT_MIN_TERM_WIDTH_PX;
  } else if (isSplit) {
    minPx = 340;
  } else if (hasSideBySideViewer) {
    minPx = WS_TREE_MIN_PX + WS_TREE_RESIZER_PX + WS_PREVIEW_MIN_SLIVER_PX;
  }
  const maxPx = Math.max(minPx, shellWidth - 380);
  const clamped = Math.min(Math.max(px, minPx), maxPx);
  pane.classList.add("has-custom-split");
  pane.style.width = clamped + "px";
  pane.style.flex = "0 0 " + clamped + "px";
  applyWorkspaceInnerSplit(pane);
}

// Apply (or clear) the inner Files / Terminal split ratio inside #ws-split-body
// when both panes are visible simultaneously, clamping each pane to a sensible
// minimum width (vertical side-by-side) or minimum height (horizontal stacked).
function applyWorkspaceInnerSplit(pane) {
  pane = pane || $("#workspace-pane");
  if (!pane) return;
  const bodyEl = pane.querySelector("#ws-split-body");
  const filesHost = pane.querySelector("#ws-files-host");
  const termHost = pane.querySelector("#ws-terminal-host");
  if (!filesHost || !termHost) return;
  const isSplit = !pane.hidden && pane.classList.contains("mode-split");
  if (!isSplit || !bodyEl) {
    filesHost.style.flex = "";
    filesHost.style.width = "";
    filesHost.style.height = "";
    termHost.style.flex = "";
    termHost.style.width = "";
    termHost.style.height = "";
    syncCompactFilesClass(pane);
    applyWorkspaceTreeSplit(filesHost);
    return;
  }
  const ratio = state.workspaceSplitRatio !== null ? state.workspaceSplitRatio : 0.5;
  const isVertical = pane.classList.contains("split-vertical");
  if (isVertical) {
    filesHost.style.height = "";
    termHost.style.height = "";
    const totalW = bodyEl.clientWidth || pane.clientWidth || 0;
    const availW = Math.max(0, totalW - WS_SPLIT_RESIZER_PX);
    if (availW >= WS_SPLIT_MIN_FILES_WIDTH_PX + WS_SPLIT_MIN_TERM_WIDTH_PX) {
      const targetPx = Math.round(availW * ratio);
      const clampedPx = Math.min(
        Math.max(targetPx, WS_SPLIT_MIN_FILES_WIDTH_PX),
        availW - WS_SPLIT_MIN_TERM_WIDTH_PX
      );
      filesHost.style.width = clampedPx + "px";
      filesHost.style.flex = "0 0 " + clampedPx + "px";
    } else {
      const pct = (ratio * 100).toFixed(2);
      filesHost.style.width = "";
      filesHost.style.flex = `0 0 calc(${pct}% - ${WS_SPLIT_RESIZER_PX / 2}px)`;
    }
    termHost.style.width = "";
    termHost.style.flex = "1 1 0%";
  } else {
    filesHost.style.width = "";
    termHost.style.width = "";
    const totalH = bodyEl.clientHeight || 0;
    const availH = Math.max(0, totalH - WS_SPLIT_RESIZER_PX);
    if (availH >= WS_SPLIT_MIN_PANE_HEIGHT_PX * 2) {
      const targetPx = Math.round(availH * ratio);
      const clampedPx = Math.min(
        Math.max(targetPx, WS_SPLIT_MIN_PANE_HEIGHT_PX),
        availH - WS_SPLIT_MIN_PANE_HEIGHT_PX
      );
      filesHost.style.height = clampedPx + "px";
      filesHost.style.flex = "0 0 " + clampedPx + "px";
    } else {
      const pct = (ratio * 100).toFixed(2);
      filesHost.style.height = "";
      filesHost.style.flex = `0 0 calc(${pct}% - ${WS_SPLIT_RESIZER_PX / 2}px)`;
    }
    termHost.style.height = "";
    termHost.style.flex = "1 1 0%";
  }
  syncCompactFilesClass(pane);
  applyWorkspaceTreeSplit(filesHost);
}

function isWorkspaceFilesCompact(pane, breakpoint) {
  breakpoint = breakpoint || (pane && pane.dataset.breakpoint) || workspaceBreakpoint();
  if (breakpoint === "medium" || breakpoint === "phone") return true;
  if (breakpoint === "narrow") return false;
  if (!pane || !pane.classList.contains("mode-split")) return false;
  const filesHost = pane.querySelector("#ws-files-host");
  const w = (filesHost && filesHost.clientWidth) || (pane && pane.clientWidth) || 0;
  if (w > 0 && w < WS_FILES_SIDE_BY_SIDE_MIN_PX) return true;
  return false;
}

function syncCompactFilesClass(pane) {
  const pod = selectedPod();
  if (!pane || !pod || !isWorkspaceFilesVisible()) return;
  const ws = getWsState(pod.id);
  const breakpoint = workspaceBreakpoint();
  const hasFile = hasWorkspaceViewerOpen(ws);
  pane.dataset.breakpoint = breakpoint;
  pane.classList.toggle("has-file", hasFile);
  const compact = isWorkspaceFilesCompact(pane, breakpoint);
  const treeVisible = !hasFile || !compact || Boolean(ws && ws.showTreeInCompactViewer);
  pane.classList.toggle("ws-files-compact", compact);
  pane.classList.toggle("tree-visible", treeVisible);
  const host = workspaceFilesHost();
  if (host && host.innerHTML !== "") {
    flushPendingViewerTargetScroll(host, ws);
  }
}

// Apply (or clear) a custom pixel width for .ws-tree-rail inside #ws-files-host
// when the tree rail and file/directory viewer sit side-by-side. Initial width
// (232px) is treated as the minimum, and widening always leaves >= 120px of
// reachable preview pane on the right.
function applyWorkspaceTreeSplit(host) {
  const pane = $("#workspace-pane");
  host = host || workspaceFilesHost();
  if (!pane || !host) return;
  const rail = host.querySelector(".ws-tree-rail");
  if (!rail) return;
  const viewer = host.querySelector(".ws-viewer-col");
  const bp = pane.dataset.breakpoint || workspaceBreakpoint();
  const compact = pane.classList.contains("ws-files-compact");
  const sideBySide = Boolean(viewer) && pane.classList.contains("has-file") && !compact && (bp === "wide" || bp === "narrow");
  if (!sideBySide || state.workspaceTreePx === null) {
    rail.style.width = "";
    rail.style.flex = "";
    return;
  }
  const hostWidth = host.clientWidth || pane.clientWidth || 0;
  const maxTreePx =
    hostWidth > 0
      ? Math.max(WS_TREE_MIN_PX, Math.floor(hostWidth - WS_PREVIEW_MIN_SLIVER_PX - WS_TREE_RESIZER_PX))
      : Math.max(WS_TREE_MIN_PX, state.workspaceTreePx);
  const clamped = Math.min(Math.max(state.workspaceTreePx, WS_TREE_MIN_PX), maxTreePx);
  rail.style.width = clamped + "px";
  rail.style.flex = "0 0 " + clamped + "px";
}

function renderWsSplitOrientationBtn() {
  if (!isWorkspaceSplitVisible()) return "";
  const orient = effectiveSplitOrientation();
  const canFlip = canFlipSplitOrientation();
  const isVert = orient === "vertical";
  const icon = isVert
    ? `<svg class="ws-orient-icon" width="13" height="13" viewBox="0 0 14 14" fill="none" aria-hidden="true"><rect x="1.5" y="1.5" width="11" height="11" rx="2" stroke="currentColor" stroke-width="1.4"/><line x1="7" y1="1.5" x2="7" y2="12.5" stroke="currentColor" stroke-width="1.4"/></svg>`
    : `<svg class="ws-orient-icon" width="13" height="13" viewBox="0 0 14 14" fill="none" aria-hidden="true"><rect x="1.5" y="1.5" width="11" height="11" rx="2" stroke="currentColor" stroke-width="1.4"/><line x1="1.5" y1="7" x2="12.5" y2="7" stroke="currentColor" stroke-width="1.4"/></svg>`;
  const label = isVert ? "Vertical" : "Horizontal";
  const tip = isVert
    ? canFlip
      ? "Vertical split (Files & Terminal side-by-side) — click to switch to horizontal stacked split"
      : "Vertical split (Files & Terminal side-by-side) — make window taller to allow stacked split"
    : canFlip
      ? "Horizontal split (Files top, Terminal bottom) — click to switch to vertical side-by-side split"
      : "Horizontal split (Files top, Terminal bottom) — widen window to allow vertical side-by-side split";
  return `<button type="button" class="ws-orient-btn" data-action="toggle-workspace-split-orientation" ${canFlip ? "" : "disabled"} title="${escAttr(tip)}" aria-label="${escAttr(tip)}">${icon}<span class="ws-orient-label">${label}</span></button>`;
}

function renderWsTopSwitcher(_pod) {
  // In narrow/phone single-pane mode the top header already renders the view
  // switcher above #workspace-pane, so omit the duplicate pane-level bar.
  if (isNarrowWorkspace()) return "";
  return `
    <div class="ws-view-bar">
      ${renderWsViewPill()}
      ${renderWsSplitOrientationBtn()}
      <button type="button" class="icon-btn ws-view-close" data-action="set-workspace-view" data-view="hidden" title="Hide panel" aria-label="Hide panel">×</button>
    </div>`;
}

// Set the responsive classes (breakpoint, ws-files-compact, has-file, tree-visible)
// that drive how the tree rail + viewer columns share the Files pane's width.
function applyWorkspacePaneClasses(pane, _pod, ws) {
  const breakpoint = workspaceBreakpoint();
  const hasFile = hasWorkspaceViewerOpen(ws);
  pane.dataset.breakpoint = breakpoint;
  pane.classList.toggle("has-file", hasFile);
  const compact = isWorkspaceFilesCompact(pane, breakpoint);
  const treeVisible = !hasFile || !compact || Boolean(ws && ws.showTreeInCompactViewer);
  pane.classList.toggle("ws-files-compact", compact);
  pane.classList.toggle("tree-visible", treeVisible);
}

function renderPaneSwitcher() {
  const dot = state.unreadShownFile ? `<span class="pane-dot"></span>` : "";
  const pod = selectedPod();
  const live = Boolean(pod && pod.vm_status && pod.vm_status.tmux_active);
  const cur = state.mobileActivePane || "chat";
  if (workspaceBreakpoint() === "phone") {
    const open = Boolean(state.paneMenuOpen);
    const curLabel = cur === "files" ? "📁 Files" : cur === "terminal" ? "&gt;_ Term" : cur === "preview" ? "🌐 Preview" : "💬 Chat";
    const triggerDot = cur !== "files" && state.unreadShownFile
      ? `<span class="pane-dot"></span>`
      : cur === "terminal" && live
        ? `<span class="pane-dot live"></span>`
        : "";
    return `
      <div class="pane-dropdown-wrap">
        <button type="button" id="pane-dropdown-btn" class="pane-dropdown-btn ${open ? "open" : ""}" data-action="toggle-pane-menu" aria-haspopup="menu" aria-expanded="${open}" title="Switch view">
          <span class="pane-dropdown-label">${curLabel}${triggerDot}</span>
          <span class="pane-dropdown-caret" aria-hidden="true">▾</span>
        </button>
        <div class="pane-dropdown-popover" id="pane-dropdown-popover" role="menu" ${open ? "" : "hidden"}>
          <button type="button" class="pane-dropdown-item ${cur === "chat" ? "active" : ""}" role="menuitem" data-action="set-mobile-pane" data-pane="chat"><span>💬 Chat</span></button>
          <button type="button" class="pane-dropdown-item ${cur === "files" ? "active" : ""}" role="menuitem" data-action="set-mobile-pane" data-pane="files"><span>📁 Files</span>${dot}</button>
          <button type="button" class="pane-dropdown-item ${cur === "terminal" ? "active" : ""}" role="menuitem" data-action="set-mobile-pane" data-pane="terminal"><span>&gt;_ Terminal</span>${live ? `<span class="pane-dot live"></span>` : ""}</button>
          ${state.podPreviewEnabled ? `<button type="button" class="pane-dropdown-item ${cur === "preview" ? "active" : ""}" role="menuitem" data-action="set-mobile-pane" data-pane="preview"><span>🌐 Preview</span></button>` : ""}
        </div>
      </div>`;
  }
  return `
    <div class="pane-switcher">
      <button type="button" class="pane-switcher-btn ${cur === "chat" ? "active" : ""}" data-action="set-mobile-pane" data-pane="chat">💬 Chat</button>
      <button type="button" class="pane-switcher-btn ${cur === "files" ? "active" : ""}" data-action="set-mobile-pane" data-pane="files">📁 Files${dot}</button>
      <button type="button" class="pane-switcher-btn ${cur === "terminal" ? "active" : ""}" data-action="set-mobile-pane" data-pane="terminal">&gt;_ Terminal${live ? `<span class="pane-dot live"></span>` : ""}</button>
      ${state.podPreviewEnabled ? `<button type="button" class="pane-switcher-btn ${cur === "preview" ? "active" : ""}" data-action="set-mobile-pane" data-pane="preview">🌐 Preview</button>` : ""}
    </div>`;
}

// Compact Files / Terminal toggle control for wide/medium thread-head + workspace
// top bar. When `canSplitWorkspace()` is true, Files and Terminal toggle
// independently so both can be open simultaneously.
function renderWsViewPill() {
  const pod = selectedPod();
  const live = Boolean(pod && pod.vm_status && pod.vm_status.tmux_active);
  const v = activeWorkspaceView();
  const filesOn = v === "files" || v === "split";
  const termOn = v === "terminal" || v === "split";
  const previewOn = v === "preview";
  const canSplit = canSplitWorkspace();
  const filesTitle =
    filesOn && termOn
      ? "Hide Files (keep Terminal open)"
      : filesOn
        ? "Hide Files"
        : termOn && canSplit
          ? "Show Files alongside Terminal"
          : "Show Files";
  const termTitle =
    termOn && filesOn
      ? "Hide Terminal (keep Files open)"
      : termOn
        ? "Hide Terminal"
        : filesOn && canSplit
          ? "Show Terminal alongside Files"
          : "Show Terminal";
  const previewTitle = previewOn ? "Hide Preview" : "Show Preview";
  return `
    <div class="ws-view-pill">
      <button type="button" class="ws-view-pill-btn ${filesOn ? "active" : ""}" data-action="set-workspace-view" data-view="files" aria-pressed="${filesOn}" title="${escAttr(filesTitle)}">📁 Files</button>
      <button type="button" class="ws-view-pill-btn ${termOn ? "active" : ""}" data-action="set-workspace-view" data-view="terminal" aria-pressed="${termOn}" title="${escAttr(termTitle)}">&gt;_ Terminal${live ? `<span class="pane-dot live"></span>` : ""}</button>
      ${state.podPreviewEnabled ? `<button type="button" class="ws-view-pill-btn ${previewOn ? "active" : ""}" data-action="set-workspace-view" data-view="preview" aria-pressed="${previewOn}" title="${escAttr(previewTitle)}">🌐 Preview</button>` : ""}
    </div>`;
}

function renderViewerBreadcrumb(ws) {
  const path = ws.filePath || ws.dirPath || "/workspace";
  const segs = String(path).split("/").filter(Boolean);
  let acc = "";
  let html = "";
  for (let i = 0; i < segs.length; i++) {
    const seg = segs[i];
    acc += "/" + seg;
    const label = i === 0 ? "/" + seg : seg;
    const isLast = i === segs.length - 1;
    if (i > 0) html += `<span class="ws-crumb-sep">/</span>`;
    if (isLast) html += `<span class="ws-crumb current" draggable="true" data-ws-drag-path="${escAttr(path)}" data-ws-drag-kind="${ws.dirPath ? "dir" : "file"}">${esc(label)}</span>`;
    else html += `<button type="button" class="ws-crumb" data-action="ws-open-dir" data-path="${escAttr(acc)}" draggable="true" data-ws-drag-path="${escAttr(acc)}" data-ws-drag-kind="dir">${esc(label)}</button>`;
  }
  return html;
}

// Recursive render of the hierarchical /workspace tree.
function renderWorkspaceTreeRows(ws, pod) {
  const root = ws.dirEntries.get("/workspace");
  if (ws.locked || isPodLocked(pod)) {
    return `
      <div class="ws-locked">
        <div class="ws-locked-icon">🔒</div>
        <div class="ws-locked-title">Encrypted workspace is locked</div>
        <button type="button" class="btn primary" data-action="open-unlock-pod" data-pod-id="${escAttr(pod.id)}">🔓 Unlock Pod</button>
      </div>`;
  }
  if (!ws.hydratedTree && ws.hydratingTree) {
    return `<div class="ws-loading"><span class="spinner"></span> Loading…</div>`;
  }
  if (ws.rootError && !root) {
    return `<div class="ws-error">${esc(ws.rootError)}</div>`;
  }
  if (!root) {
    return `<div class="ws-loading"><span class="spinner"></span> Loading…</div>`;
  }
  const rows = [];
  renderTreeChildren(ws, "/workspace", 0, rows);
  return rows.join("");
}

function renderTreeChildren(ws, dirPath, depth, rows) {
  const entries = ws.dirEntries.get(dirPath) || [];
  for (const ent of entries) {
    if (ent.path === "/workspace/.ratchet") continue; // internal control-plane dir
    if (ent.is_dir) {
      const open = ws.openDirs.has(ent.path);
      const loading = ws.loadingDirs.has(ent.path);
      const knownChildren = ws.dirEntries.get(ent.path);
      const isEmpty = knownChildren ? knownChildren.length === 0 : Boolean(ent.empty);
      const chev = isEmpty && !open ? "" : open ? "▾" : "▸";
      const rightSlot = loading
        ? `<span class="spinner ws-tree-spinner"></span>`
        : isEmpty
          ? `<span class="ws-tree-empty-tag">(empty)</span>`
          : "";
      rows.push(
        `<button type="button" class="ws-tree-row ws-tree-dir ${open ? "open" : ""} ${isEmpty ? "is-empty" : ""} ${ws.dirPath === ent.path ? "active" : ""}" data-action="ws-toggle-dir" data-path="${escAttr(ent.path)}" draggable="true" data-ws-drag-path="${escAttr(ent.path)}" data-ws-drag-kind="dir" title="${escAttr(ent.path)}" style="padding-left:${8 + depth * 14}px"><span class="ws-tree-chev">${chev}</span><span class="ws-tree-icon">${open ? "📂" : "📁"}</span><span class="ws-tree-name">${esc(ent.name)}</span>${rightSlot}</button>`
      );
      if (open) {
        if (ws.dirErrors.has(ent.path)) {
          rows.push(`<div class="ws-tree-row ws-tree-error" style="padding-left:${8 + (depth + 1) * 14}px">${esc(ws.dirErrors.get(ent.path))}</div>`);
        } else if (!isEmpty) {
          renderTreeChildren(ws, ent.path, depth + 1, rows);
        }
      }
    } else {
      const active = ws.filePath === ent.path;
      rows.push(
        `<button type="button" class="ws-tree-row ws-tree-file ${active ? "active" : ""}" data-action="ws-open-file" data-path="${escAttr(ent.path)}" draggable="true" data-ws-drag-path="${escAttr(ent.path)}" data-ws-drag-kind="file" title="${escAttr(ent.path)}" style="padding-left:${8 + depth * 14}px"><span class="ws-tree-chev"></span><span class="ws-tree-icon">${fileIcon(ent.name)}</span><span class="ws-tree-name">${esc(ent.name)}</span><span class="ws-tree-size">${fmtBytes(ent.size)}</span></button>`
      );
    }
  }
}

function renderWorkspaceTreeHeader(pod, ws) {
  const rootActive = Boolean(ws && !ws.filePath && ws.dirPath === "/workspace");
  const showPreviewBtn = Boolean(ws && ws.showTreeInCompactViewer && hasWorkspaceViewerOpen(ws));
  return `
    <div class="ws-tree-title-row">
      <div class="ws-tree-title">
        <span class="ws-tree-title-icon">📂</span>
        <span class="ws-tree-title-text ${rootActive ? "active" : ""}" data-action="ws-open-dir" data-path="/workspace" draggable="true" data-ws-drag-path="/workspace" data-ws-drag-kind="dir" title="Click to preview /workspace · Drag into chat to reference">/workspace</span>
      </div>
      ${showPreviewBtn ? `<button type="button" class="btn small ghost ws-tree-preview-btn" data-action="ws-toggle-tree" title="Return to open preview">Preview →</button>` : ""}
    </div>
    <div class="ws-tree-actions-row">
      <button type="button" class="btn small ghost" data-action="ws-upload-pick" title="Upload files into /workspace">⬆ Upload</button>
      <button type="button" class="btn small ghost" data-action="ws-collapse-all" title="Collapse all folders">⊟ Collapse</button>
      <button type="button" class="btn small ghost ws-tree-refresh-btn" data-action="ws-refresh" title="Refresh files">↻</button>
    </div>`;
}

function renderLineNumberedCode(content, ws) {
  const filePath = (ws && ws.file && (ws.file.path || ws.file.name)) || (ws && ws.filePath) || "";
  const res = highlightSourceLines(content, filePath);
  const codeCls = res.highlighted ? "fv-code hljs" : "fv-code";
  return `
    <div class="ws-viewer-scroll fv-scroll">
      <div class="fv-lines">${res.lines
        .map((line, i) => {
          const n = i + 1;
          const inHl = ws.startLine > 0 && n >= ws.startLine && n <= (ws.endLine || ws.startLine);
          const body = res.highlighted ? line || " " : esc(line) || " ";
          return `<div class="fv-line ${inHl ? "highlighted" : ""}" id="fv-line-${n}" data-line="${n}"><span class="fv-ln" data-action="ws-click-line" data-line="${n}">${n}</span><span class="${codeCls}">${body}</span></div>`;
        })
        .join("")}</div>
    </div>`;
}

function renderTruncatedBanner(file) {
  if (!file.truncated) return "";
  return `<div class="fv-truncated-banner">Showing first 1 MB of ${fmtBytes(file.total_size)} — Download raw file to view all.</div>`;
}

function workspaceImagePreviewURL(file, ws) {
  const raw = (file && file.raw_url) || "";
  if (!raw) return "";
  const ver = `${(file && file.content_hash) || ""}_${(file && file.total_size) || 0}_${(ws && ws.fileCacheBust) || 0}`;
  return `${raw}${raw.includes("?") ? "&" : "?"}v=${encodeURIComponent(ver)}`;
}

function renderImagePreview(file, ws) {
  const src = workspaceImagePreviewURL(file, ws);
  return `
    <div class="ws-image-stage">
      <img src="${escAttr(src)}" alt="${escAttr(file.name || file.path)}" class="ws-preview-img" data-action="ws-open-image" data-src="${escAttr(src)}" />
    </div>
    <div class="ws-image-caption">${esc(file.name || file.path)} · ${fmtBytes(file.total_size)}</div>`;
}

function renderSVGPreview(content) {
  const sanitized = sanitizeSVGCached(String(content ?? ""));
  if (sanitized) return `<div class="ws-svg-preview">${sanitized}</div>`;
  return `<div class="visual-error">Could not parse this SVG.</div>`;
}

function workspaceFileDownloadAttrs(file) {
  const dlName = (file && (file.name || String(file.path || "").split("/").filter(Boolean).pop())) || "download";
  const raw = (file && file.raw_url) || "";
  const dlHref = raw ? `${raw}${raw.includes("?") ? "&" : "?"}download=1` : "#";
  return { dlName, dlHref };
}

function renderBinaryCard(file) {
  const { dlName, dlHref } = workspaceFileDownloadAttrs(file);
  return `
    <div class="ws-binary">
      <div class="ws-binary-icon">🧩</div>
      <div class="ws-binary-name">${esc(file.name || file.path)}</div>
      <div class="ws-binary-meta">${esc(file.mime || "application/octet-stream")} · ${fmtBytes(file.total_size)}</div>
      <a class="btn primary" href="${escAttr(dlHref)}" download="${escAttr(dlName)}">⬇ Download File</a>
    </div>`;
}

function renderFileBody(ws, pod) {
  const f = ws.file;
  if (f.kind === "binary") return renderBinaryCard(f);
  const isSvg = f.kind === "image" && f.content != null && /\.svg$/i.test(f.name || f.path || "");
  if (f.kind === "image" && !isSvg) return renderImagePreview(f, ws);
  if (f.kind === "image" && isSvg) {
    if (ws.mdView === "raw") return renderTruncatedBanner(f) + renderLineNumberedCode(f.content, ws);
    return renderTruncatedBanner(f) + renderSVGPreview(f.content);
  }
  if (f.kind === "markdown") {
    if (ws.mdView === "raw") return renderTruncatedBanner(f) + renderLineNumberedCode(f.content, ws);
    return renderTruncatedBanner(f) + `<div class="ws-md-wrap"><div class="ws-md-rendered msg-content">${renderMarkdown(f.content)}</div></div>`;
  }
  return renderTruncatedBanner(f) + renderLineNumberedCode(f.content, ws);
}

function renderViewerTargetBadge(ws) {
  if (!ws) return "";
  if (ws.file && ws.file.kind === "markdown" && ws.mdView === "rendered" && ws.anchor) {
    const label = ws.anchor.length > 28 ? ws.anchor.slice(0, 28) + "…" : ws.anchor;
    return `<button type="button" class="btn small ghost fv-line-badge" data-action="ws-jump-highlight" title="${escAttr(`Jump to #${ws.anchor}`)}">#${esc(label)}</button><button type="button" class="btn small ghost" data-action="ws-clear-highlight" title="Clear section target">×</button>`;
  }
  if (ws.startLine > 0) {
    return `<button type="button" class="btn small ghost fv-line-badge" data-action="ws-jump-highlight" title="Jump to highlighted line">L${ws.startLine}${ws.endLine > ws.startLine ? "–" + ws.endLine : ""}</button><button type="button" class="btn small ghost" data-action="ws-clear-highlight" title="Clear highlight">×</button>`;
  }
  return "";
}

function renderViewerHeader(ws, pod) {
  const f = ws.file;
  const { dlName, dlHref } = workspaceFileDownloadAttrs(f);
  const name = f ? f.name || f.path : ws.filePath.split("/").pop();
  const isMarkdown = Boolean(f) && f.kind === "markdown";
  const isSvg = Boolean(f) && f.kind === "image" && f.content != null && /\.svg$/i.test(f.name || f.path || "");
  const showMdToggle = isMarkdown || isSvg;
  const tabs = isSvg
    ? [["rendered", "Preview"], ["raw", "Raw"]]
    : [["rendered", "Rendered"], ["raw", "Raw"]];
  const copyBtn = f && f.content ? `<button type="button" class="btn small ghost" data-action="ws-copy" title="Copy content">Copy</button>` : "";
  const lineBadge = renderViewerTargetBadge(ws);
  const isPhone = workspaceBreakpoint() === "phone";
  const treeToggle = `<button type="button" class="btn small ghost ws-tree-toggle-btn" data-action="ws-toggle-tree" title="${isPhone ? "Back to tree" : "Toggle tree"}">${isPhone ? "← Tree" : "🌲 Tree"}</button>`;
  const langInfo =
    f && f.content != null && (f.kind === "text" || ((isMarkdown || isSvg) && ws.mdView === "raw"))
      ? detectCodeLanguage(f.path || f.name || ws.filePath, f.content)
      : null;
  const langBadge = langInfo ? `<span class="ws-file-lang">${esc(langInfo.label)}</span>` : "";
  return `
    <div class="ws-viewer-header">
      <div class="ws-viewer-breadcrumb">
        <span class="ws-file-icon">${fileIcon(name)}</span>
        <div class="ws-crumbs">${renderViewerBreadcrumb(ws)}</div>
      </div>
      <div class="ws-file-toolbar">
        <span class="ws-file-size">${f ? fmtBytes(f.total_size) : ""}</span>
        ${langBadge}
        <span class="ws-line-badge-slot">${lineBadge}</span>
        <span class="ws-file-toolbar-spacer"></span>
        ${showMdToggle ? `<div class="ws-seg">${tabs.map(([v, l]) => `<button type="button" class="ws-seg-btn ${ws.mdView === v ? "active" : ""}" data-action="ws-set-md-view" data-view="${v}">${l}</button>`).join("")}</div>` : ""}
        ${copyBtn}
        ${f ? `<a class="btn small ghost" href="${escAttr(dlHref)}" download="${escAttr(dlName)}" title="Download ${escAttr(dlName)}">⬇</a>` : ""}
        ${treeToggle}
        <button type="button" class="btn small ghost" data-action="ws-close-file" title="Close file">×</button>
      </div>
    </div>`;
}

function fileExtForSort(name) {
  const n = String(name || "");
  const i = n.lastIndexOf(".");
  return i > 0 ? n.slice(i + 1).toLowerCase() : "";
}

function fileExtLabel(name) {
  const n = String(name || "");
  const i = n.lastIndexOf(".");
  if (i <= 0 || i === n.length - 1) return "";
  const ext = n.slice(i + 1).toUpperCase();
  return ext.length > 6 ? ext.slice(0, 6) : ext;
}

function sortGalleryEntries(list, sortBy, order) {
  const dir = order === "desc" ? -1 : 1;
  const cmp = (a, b) => {
    if (sortBy === "modified") {
      const am = Date.parse(a.mod_time || "") || 0;
      const bm = Date.parse(b.mod_time || "") || 0;
      if (am !== bm) return (am - bm) * dir;
    } else if (sortBy === "size") {
      const as = Number(a.size) || 0;
      const bs = Number(b.size) || 0;
      if (as !== bs) return (as - bs) * dir;
    } else if (sortBy === "type") {
      const ae = fileExtForSort(a.name);
      const be = fileExtForSort(b.name);
      const c = ae.localeCompare(be, undefined, { sensitivity: "base" });
      if (c !== 0) return c * dir;
    }
    return a.name.localeCompare(b.name, undefined, { numeric: true, sensitivity: "base" }) * dir;
  };
  return [...list].sort(cmp);
}

function renderDirectoryViewerHeader(ws, pod, entries) {
  const nFolders = entries.filter((e) => e.is_dir).length;
  const nImages = entries.filter((e) => !e.is_dir && /\.(png|jpe?g|gif|webp|svg|bmp|avif|ico)$/i.test(e.name)).length;
  const nFiles = entries.length - nFolders - nImages;
  const summary =
    entries.length === 0
      ? "Empty folder"
      : `${nFolders} folder${nFolders === 1 ? "" : "s"} · ${nImages} image${nImages === 1 ? "" : "s"} · ${nFiles} file${nFiles === 1 ? "" : "s"}`;
  const sort = ws.gallerySort || "name";
  const order = ws.galleryOrder || "asc";
  const zoom = ws.galleryZoom;
  const isPhone = workspaceBreakpoint() === "phone";
  const treeToggle = `<button type="button" class="btn small ghost ws-tree-toggle-btn" data-action="ws-toggle-tree" title="${isPhone ? "Back to tree" : "Toggle tree"}">${isPhone ? "← Tree" : "🌲 Tree"}</button>`;
  return `
    <div class="ws-viewer-header">
      <div class="ws-viewer-breadcrumb">
        <span class="ws-file-icon">📂</span>
        <div class="ws-crumbs">${renderViewerBreadcrumb(ws)}</div>
      </div>
      <div class="ws-file-toolbar ws-dir-toolbar">
        <span class="ws-dir-summary">${esc(summary)}</span>
        <select class="ws-gallery-sort-select" data-action="ws-gallery-sort" aria-label="Sort directory items">
          <option value="name" ${sort === "name" ? "selected" : ""}>Name</option>
          <option value="modified" ${sort === "modified" ? "selected" : ""}>Modified</option>
          <option value="size" ${sort === "size" ? "selected" : ""}>Size</option>
          <option value="type" ${sort === "type" ? "selected" : ""}>Type</option>
        </select>
        <button type="button" class="btn small ghost ws-gallery-order-btn" data-action="ws-gallery-order" title="Toggle sort direction">${order === "asc" ? "↑ Asc" : "↓ Desc"}</button>
        <div class="ws-gallery-zoom-wrap" title="Gallery thumbnail zoom">
          <button type="button" class="icon-btn ws-zoom-step" data-action="ws-gallery-zoom-step" data-delta="-32" aria-label="Smaller thumbnails">−</button>
          <input type="range" class="ws-gallery-zoom-slider" min="96" max="340" step="8" value="${zoom}" aria-label="Gallery zoom" />
          <button type="button" class="icon-btn ws-zoom-step" data-action="ws-gallery-zoom-step" data-delta="32" aria-label="Larger thumbnails">+</button>
        </div>
        <span class="ws-file-toolbar-spacer"></span>
        ${treeToggle}
        <button type="button" class="btn small ghost" data-action="ws-close-file" title="Close directory preview">×</button>
      </div>
    </div>`;
}

function renderGalleryImageCard(pod, ent) {
  const baseRawUrl = `/api/pods/${encodeURIComponent(pod.id)}/files?path=${encodeURIComponent(ent.path)}`;
  const ver = `${ent.mod_time || ""}_${ent.size || 0}`;
  const rawUrl = `${baseRawUrl}&v=${encodeURIComponent(ver)}`;
  const dl = baseRawUrl + "&download=1";
  return `
    <div class="ws-gallery-card is-image" draggable="true" data-ws-drag-path="${escAttr(ent.path)}" data-ws-drag-kind="file">
      <div class="ws-gallery-stage" data-action="ws-open-file" data-path="${escAttr(ent.path)}" title="${escAttr(ent.name)}">
        <img class="ws-gallery-img" loading="lazy" src="${escAttr(rawUrl)}" alt="${escAttr(ent.name)}" />
        <span class="ws-gallery-overlay">
          <button type="button" class="ws-gallery-act" data-action="zoom-image" data-src="${escAttr(rawUrl)}" title="Lightbox zoom">🔍</button>
          <button type="button" class="ws-gallery-act" data-action="annotate-image" data-src="${escAttr(rawUrl)}" title="Annotate in Draw Studio">✏️</button>
          <a class="ws-gallery-act" data-action="ws-download" href="${escAttr(dl)}" download="${escAttr(ent.name)}" title="Download ${escAttr(ent.name)}">⬇</a>
        </span>
      </div>
      <div class="ws-gallery-caption">
        <span class="ws-gallery-name" title="${escAttr(ent.name)}">${esc(ent.name)}</span>
        <span class="ws-gallery-meta">${fmtBytes(ent.size)}${ent.mod_time ? " · " + fmtShortWhen(ent.mod_time) : ""}</span>
      </div>
    </div>`;
}

function renderGalleryDirCard(ws, ent) {
  const known = ws.dirEntries.get(ent.path);
  const badge = known ? (known.length === 0 ? "(empty)" : `${known.length} items`) : ent.empty ? "(empty)" : "";
  return `
    <div class="ws-gallery-card is-dir" data-action="ws-open-dir" data-path="${escAttr(ent.path)}" draggable="true" data-ws-drag-path="${escAttr(ent.path)}" data-ws-drag-kind="dir">
      <div class="ws-gallery-thumb is-folder">📁</div>
      <div class="ws-gallery-caption">
        <span class="ws-gallery-name" title="${escAttr(ent.name)}">${esc(ent.name)}${badge ? ` <span class="ws-gallery-badge">${esc(badge)}</span>` : ""}</span>
        <span class="ws-gallery-meta">${ent.mod_time ? fmtShortWhen(ent.mod_time) : ""}</span>
      </div>
    </div>`;
}

function renderGalleryFileCard(ent) {
  const ext = fileExtLabel(ent.name);
  return `
    <div class="ws-gallery-card is-file" data-action="ws-open-file" data-path="${escAttr(ent.path)}" draggable="true" data-ws-drag-path="${escAttr(ent.path)}" data-ws-drag-kind="file">
      <div class="ws-gallery-thumb is-file">${fileIcon(ent.name)}${ext ? `<span class="ws-gallery-ext">${esc(ext)}</span>` : ""}</div>
      <div class="ws-gallery-caption">
        <span class="ws-gallery-name" title="${escAttr(ent.name)}">${esc(ent.name)}</span>
        <span class="ws-gallery-meta">${fmtBytes(ent.size)}</span>
      </div>
    </div>`;
}

function renderDirectoryViewer(pod, ws) {
  const entries = ws.dirEntries.get(ws.dirPath) || [];
  const header = renderDirectoryViewerHeader(ws, pod, entries);
  if (ws.loadingDirs.has(ws.dirPath) || (!ws.dirEntries.has(ws.dirPath) && ws.hydratingTree)) {
    return header + `<div class="ws-body"><div class="ws-loading"><span class="spinner"></span> Loading…</div></div>`;
  }
  if (ws.dirErrors.has(ws.dirPath)) {
    return header + `<div class="ws-body"><div class="ws-error">${esc(ws.dirErrors.get(ws.dirPath))}</div></div>`;
  }
  const sort = ws.gallerySort || "name";
  const order = ws.galleryOrder || "asc";
  const zoom = ws.galleryZoom;
  const images = entries.filter((e) => !e.is_dir && /\.(png|jpe?g|gif|webp|svg|bmp|avif|ico)$/i.test(e.name));
  const others = entries.filter((e) => e.is_dir || !/\.(png|jpe?g|gif|webp|svg|bmp|avif|ico)$/i.test(e.name));
  const sortedImages = sortGalleryEntries(images, sort, order);
  const folders = sortGalleryEntries(others.filter((e) => e.is_dir), sort, order);
  const files = sortGalleryEntries(others.filter((e) => !e.is_dir), sort, order);

  let body = "";
  if (entries.length === 0) {
    body = `<div class="ws-dir-empty">📂 This folder is empty — drag files here to upload</div>`;
  } else {
    if (sortedImages.length) {
      const headCls = folders.length || files.length ? "" : " subtle";
      body += `<div class="ws-gallery-section-head${headCls}">Images (${sortedImages.length})</div>`;
      body += `<div class="ws-image-gallery-grid">${sortedImages.map((ent) => renderGalleryImageCard(pod, ent)).join("")}</div>`;
    }
    if (folders.length || files.length) {
      body += `<div class="ws-items-gallery-grid">${folders.map((ent) => renderGalleryDirCard(ws, ent)).join("")}${files.map((ent) => renderGalleryFileCard(ent)).join("")}</div>`;
    }
  }
  return header + `<div class="ws-body"><div class="ws-dir-gallery-scroll" style="--ws-thumb-size:${zoom}px">${body}</div></div>`;
}

function renderViewerContent(pod, ws) {
  if (ws.locked || isPodLocked(pod)) {
    return `
      <div class="ws-locked">
        <div class="ws-locked-icon">🔒</div>
        <div class="ws-locked-title">Encrypted workspace is locked</div>
        <button type="button" class="btn primary" data-action="open-unlock-pod" data-pod-id="${escAttr(pod.id)}">🔓 Unlock Pod</button>
      </div>`;
  }
  if (!ws.filePath && ws.dirPath) return renderDirectoryViewer(pod, ws);
  const header = renderViewerHeader(ws, pod);
  if (ws.fileLoading) {
    return header + `<div class="ws-body"><div class="ws-loading"><span class="spinner"></span> Loading…</div></div>`;
  }
  if (ws.fileDeleted) {
    const name = String(ws.filePath || "").split("/").filter(Boolean).pop() || ws.filePath;
    return (
      header +
      `<div class="ws-body"><div class="ws-empty ws-file-deleted"><div style="font-size:22px; margin-bottom:6px">🗑️</div><div><strong>${esc(name)}</strong> was deleted on disk.</div><div class="muted small" style="margin-top:4px">${esc(ws.filePath)}</div></div></div>`
    );
  }
  if (ws.fileError) {
    return header + `<div class="ws-body"><div class="ws-error">${esc(ws.fileError)}</div></div>`;
  }
  if (ws.file) {
    return header + `<div class="ws-body">${renderFileBody(ws, pod)}</div>`;
  }
  return header + `<div class="ws-body"><div class="ws-loading"><span class="spinner"></span> Loading…</div></div>`;
}

function scrollAndFlashCodeLines(pane, startLine, endLine, shouldFlash = true) {
  if (!pane || !(startLine > 0)) return false;
  const last = endLine && endLine >= startLine ? endLine : startLine;
  const lineEl = pane.querySelector(`#fv-line-${startLine}`);
  if (!lineEl) return false;
  if (typeof lineEl.scrollIntoView === "function") {
    lineEl.scrollIntoView({ block: "center" });
  }
  if (shouldFlash) {
    const cap = Math.min(last, startLine + 200);
    for (let n = startLine; n <= cap; n++) {
      const el = n === startLine ? lineEl : pane.querySelector(`#fv-line-${n}`);
      if (el) flashTargetElement(el);
    }
  }
  return true;
}

function scrollViewerToActiveTarget(pane, ws, opts = {}) {
  if (!pane || !ws || !ws.file) return false;
  const flash = opts.flash !== false;
  if (ws.file.kind === "markdown" && ws.mdView === "rendered" && ws.anchor) {
    const mdHost = pane.querySelector(".ws-md-rendered");
    const heading = findHeadingByAnchor(mdHost, ws.anchor);
    if (heading) {
      if (typeof heading.scrollIntoView === "function") {
        heading.scrollIntoView({ block: "start" });
      }
      if (flash) flashTargetElement(heading);
      return true;
    }
  }
  if (ws.startLine > 0) {
    return scrollAndFlashCodeLines(pane, ws.startLine, ws.endLine, flash);
  }
  return false;
}

function isViewerHiddenBehindCompactTree(pane, ws) {
  if (!pane || !ws || !ws.showTreeInCompactViewer) return false;
  return pane.classList.contains("ws-files-compact") || pane.dataset.breakpoint === "phone";
}

function hasPendingViewerTargetScroll(pane, ws) {
  return Boolean(
    ws &&
      ws._needsTargetScroll &&
      ws.file &&
      (ws.anchor || ws.startLine > 0) &&
      !isViewerHiddenBehindCompactTree(pane || $("#workspace-pane"), ws)
  );
}

function flushPendingViewerTargetScroll(hostOrPane, ws) {
  if (!hostOrPane || !ws || !ws.file || !ws._needsTargetScroll || !(ws.anchor || ws.startLine > 0)) {
    return;
  }
  const wsPane = $("#workspace-pane");
  if (isViewerHiddenBehindCompactTree(wsPane, ws)) return;
  ws._needsTargetScroll = false;
  requestAnimationFrame(() => {
    scrollViewerToActiveTarget(hostOrPane, ws, { flash: true });
  });
}

function postProcessViewer(pane, pod, ws) {
  if (ws.file && ws.file.kind === "markdown" && ws.mdView === "rendered") {
    const mdHost = pane.querySelector(".ws-md-rendered");
    if (mdHost) {
      rewriteWorkspaceFileAssets(mdHost, ws.file, pod);
      if (ws.fileCacheBust) {
        for (const img of [...mdHost.querySelectorAll("img")]) {
          const src = img.getAttribute("src") || "";
          if (src.startsWith("/api/pods/") && src.includes("/files?") && !/[?&]v=/.test(src)) {
            img.setAttribute("src", `${src}&v=${ws.fileCacheBust}`);
          }
        }
      }
      hydrateVisuals(mdHost, pod);
    }
  }
  flushPendingViewerTargetScroll(pane, ws);
}

function wsSignature(pod, ws) {
  const parts = [
    pod.id,
    ws.locked || isPodLocked(pod) ? 1 : 0,
    ws.hydratedTree ? 1 : 0,
    ws.hydratingTree ? 1 : 0,
    ws.rootError,
    ws.dirPath,
    ws.filePath,
    ws.fileLoading ? 1 : 0,
    ws.fileDeleted ? 1 : 0,
    ws.fileError,
    ws.mdView,
    ws.startLine,
    ws.endLine,
    ws.anchor || "",
    ws.showTreeInCompactViewer ? 1 : 0,
    workspaceBreakpoint() === "phone" ? 1 : 0,
    ws.gallerySort,
    ws.galleryOrder,
    ws.galleryZoom,
    JSON.stringify([...ws.openDirs].sort()),
    JSON.stringify([...ws.loadingDirs].sort()),
  ];
  for (const k of [...ws.dirEntries.keys()].sort()) {
    parts.push(
      k + ":" + (ws.dirEntries.get(k) || []).map((e) => (e.is_dir ? (e.empty ? "de" : "d") : "f") + e.name + ":" + e.size + ":" + (e.mod_time || "")).join(",")
    );
  }
  for (const k of [...ws.dirErrors.keys()].sort()) {
    parts.push("err:" + k + ":" + ws.dirErrors.get(k));
  }
  if (ws.file) {
    parts.push(
      "file:" +
        JSON.stringify([
          ws.file.path,
          ws.file.kind,
          ws.file.truncated,
          ws.file.total_size,
          ws.file.content_hash || fastStringHash(ws.file.content),
          ws.fileCacheBust || 0,
        ])
    );
  }
  return parts.join("|");
}

function updateFileToolbarBadge(pane, ws) {
  const slot = pane && pane.querySelector(".ws-line-badge-slot");
  if (!slot) return;
  slot.innerHTML = renderViewerTargetBadge(ws);
}

function workspaceFilesHost() {
  const pane = $("#workspace-pane");
  return pane ? pane.querySelector("#ws-files-host") : null;
}

// Capture focus ONLY when focus currently sits inside `container`, so rebuilding
// workspace DOM nodes neither steals focus from elsewhere (composer, terminal)
// nor drops keyboard focus to document.body when a tree row was focused.
function captureWorkspaceFocusWithin(container) {
  const active = document.activeElement;
  if (!container || !active || active === document.body || !container.contains(active)) return null;
  if (active.matches("input, textarea, select, [contenteditable='true']")) return null;
  const ds = active.dataset || {};
  if (!ds.action && !ds.path) return null;
  return {
    action: ds.action || "",
    path: ds.path || "",
    view: ds.view || "",
    line: ds.line || "",
  };
}

function restoreWorkspaceFocusWithin(container, snap) {
  if (!container || !snap) return;
  const candidates = container.querySelectorAll("button, [tabindex]");
  for (const el of candidates) {
    const ds = el.dataset || {};
    if (
      (snap.action || "") === (ds.action || "") &&
      (snap.path || "") === (ds.path || "") &&
      (snap.view || "") === (ds.view || "") &&
      (snap.line || "") === (ds.line || "")
    ) {
      try {
        el.focus({ preventScroll: true });
      } catch {
        /* ignore */
      }
      return;
    }
  }
}

function renderWorkspacePane(pod, ws) {
  const pane = $("#workspace-pane");
  if (!pane) return;
  ensureWorkspacePaneDOM(pane);
  const host = pane.querySelector("#ws-files-host");
  if (!host) return;
  const lockedNow = Boolean(ws.locked || isPodLocked(pod));
  const hasViewer = hasWorkspaceViewerOpen(ws);

  // Preserve the tree + viewer scroll positions and in-pane focus across a full rebuild.
  const focusSnap = captureWorkspaceFocusWithin(host);
  const oldTreeScroll = host.querySelector(".ws-tree-scroll");
  const oldViewerScroll = host.querySelector(WS_VIEWER_SCROLL_SEL);
  const treeScrollTop = oldTreeScroll ? oldTreeScroll.scrollTop : 0;
  const treeScrollLeft = oldTreeScroll ? oldTreeScroll.scrollLeft : 0;
  const viewerScrollTop = oldViewerScroll ? oldViewerScroll.scrollTop : 0;
  const viewerScrollLeft = oldViewerScroll ? oldViewerScroll.scrollLeft : 0;

  host.dataset.podId = pod.id;
  host.dataset.locked = String(lockedNow);
  host.dataset.signature = wsSignature(pod, ws);
  applyWorkspacePaneClasses(pane, pod, ws);
  const jumpingToHighlight = hasPendingViewerTargetScroll(pane, ws);

  host.innerHTML = `
    <div class="ws-tree-rail">
      <div class="ws-tree-header">${renderWorkspaceTreeHeader(pod, ws)}</div>
      ${renderWorkspaceUploadStatus(ws)}
      <div class="ws-tree-scroll">${renderWorkspaceTreeRows(ws, pod)}</div>
    </div>
    ${hasViewer ? `<div class="ws-tree-resizer" id="ws-tree-resizer" role="separator" aria-orientation="vertical" aria-label="Resize file browser tree" title="Drag to widen file tree (double-click to reset)"></div><div class="ws-viewer-col">${renderViewerContent(pod, ws)}</div>` : ""}`;

  applyWorkspaceTreeSplit(host);

  const treeScroll = host.querySelector(".ws-tree-scroll");
  if (treeScroll) {
    treeScroll.scrollTop = treeScrollTop;
    treeScroll.scrollLeft = treeScrollLeft;
  }
  const viewerScroll = host.querySelector(WS_VIEWER_SCROLL_SEL);
  if (viewerScroll && !jumpingToHighlight) {
    viewerScroll.scrollTop = viewerScrollTop;
    viewerScroll.scrollLeft = viewerScrollLeft;
  }

  postProcessViewer(host, pod, ws);
  if (viewerScroll && !jumpingToHighlight && (viewerScrollTop > 0 || viewerScrollLeft > 0)) {
    requestAnimationFrame(() => {
      const cur = host.querySelector(WS_VIEWER_SCROLL_SEL);
      if (cur) {
        cur.scrollTop = viewerScrollTop;
        cur.scrollLeft = viewerScrollLeft;
      }
    });
  }
  restoreWorkspaceFocusWithin(host, focusSnap);
  revealWorkspacePath(host, ws);
}

// Update only the tree rail (header + rows), preserving its scrollTop and
// leaving an open File Viewer untouched (no markdown re-parse).
function renderWorkspaceTree(pod, ws) {
  const host = workspaceFilesHost();
  if (!host) return;
  const rail = host.querySelector(".ws-tree-rail");
  const header = rail && rail.querySelector(".ws-tree-header");
  const scroll = rail && rail.querySelector(".ws-tree-scroll");
  if (!header || !scroll) {
    renderWorkspacePane(pod, ws);
    return;
  }
  const focusSnap = captureWorkspaceFocusWithin(rail);
  host.dataset.signature = wsSignature(pod, ws);
  const pane = $("#workspace-pane");
  if (pane) applyWorkspacePaneClasses(pane, pod, ws);
  header.innerHTML = renderWorkspaceTreeHeader(pod, ws);
  const prevTop = scroll.scrollTop;
  const prevLeft = scroll.scrollLeft;
  scroll.innerHTML = renderWorkspaceTreeRows(ws, pod);
  scroll.scrollTop = prevTop;
  scroll.scrollLeft = prevLeft;
  syncWorkspaceUploadStatus(pod.id);
  restoreWorkspaceFocusWithin(rail, focusSnap);
  revealWorkspacePath(host, ws);
}

// Update only the File Viewer column (preserving the tree rail and viewer scroll untouched).
function renderWorkspaceViewer(pod, ws, opts = {}) {
  const host = workspaceFilesHost();
  if (!host) return;
  const col = host.querySelector(".ws-viewer-col");
  if (!col) {
    renderWorkspacePane(pod, ws);
    const pane = $("#workspace-pane");
    if (pane) applyWorkspaceSplit(pane);
    if (isWorkspaceTerminalVisible()) requestAnimationFrame(fitActiveTerminal);
    return;
  }
  const focusSnap = captureWorkspaceFocusWithin(col);
  const oldScroll = col.querySelector(WS_VIEWER_SCROLL_SEL);
  const prevTop = oldScroll ? oldScroll.scrollTop : 0;
  const prevLeft = oldScroll ? oldScroll.scrollLeft : 0;

  host.dataset.signature = wsSignature(pod, ws);
  const pane = $("#workspace-pane");
  if (pane) applyWorkspacePaneClasses(pane, pod, ws);
  const keepScroll = opts.preserveScroll !== false && !hasPendingViewerTargetScroll(pane, ws);
  col.innerHTML = renderViewerContent(pod, ws);
  const newScroll = col.querySelector(WS_VIEWER_SCROLL_SEL);
  if (newScroll && keepScroll) {
    newScroll.scrollTop = prevTop;
    newScroll.scrollLeft = prevLeft;
  }
  postProcessViewer(host, pod, ws);
  if (newScroll && keepScroll && (prevTop > 0 || prevLeft > 0)) {
    requestAnimationFrame(() => {
      const cur = col.querySelector(WS_VIEWER_SCROLL_SEL);
      if (cur) {
        cur.scrollTop = prevTop;
        cur.scrollLeft = prevLeft;
      }
    });
  }
  restoreWorkspaceFocusWithin(col, focusSnap);
}

function revealWorkspacePath(host, ws) {
  if (!ws._revealPath) return;
  const path = ws._revealPath;
  if (path === "/workspace") {
    ws._revealPath = null; // the root has no row to highlight
    return;
  }
  const scroll = host.querySelector(".ws-tree-scroll");
  if (!scroll) return;
  const row = [...scroll.querySelectorAll(".ws-tree-row")].find((r) => r.dataset.path === path);
  if (row) {
    ws._revealPath = null;
    requestAnimationFrame(() => {
      if (row.scrollIntoView) row.scrollIntoView({ block: "center" });
    });
  }
}

function renderWorkspacePaneIfVisible(podId) {
  if (!isWorkspaceFilesVisibleForPod(podId)) return;
  const pod = state.pods.find((p) => p.id === podId);
  const pane = $("#workspace-pane");
  if (!pod || !pane) return;
  renderWorkspacePane(pod, getWsState(podId));
  applyWorkspaceSplit(pane);
  if (isWorkspaceTerminalVisible()) requestAnimationFrame(fitActiveTerminal);
}

function renderWorkspaceTreeIfVisible(podId) {
  if (!isWorkspaceFilesVisibleForPod(podId)) return;
  const pod = state.pods.find((p) => p.id === podId);
  if (!pod) return;
  renderWorkspaceTree(pod, getWsState(podId));
}

function renderWorkspaceViewerIfVisible(podId, opts = {}) {
  if (!isWorkspaceFilesVisibleForPod(podId)) return;
  const pod = state.pods.find((p) => p.id === podId);
  if (!pod) return;
  renderWorkspaceViewer(pod, getWsState(podId), opts);
}

// After a tree mutation, refresh the rail only — unless the mutation surfaced a
// locked/root error that must also propagate to the open File Viewer.
function renderWorkspaceAfterMutation(podId) {
  const ws = getWsState(podId);
  if (ws.dirPath) {
    renderWorkspacePaneIfVisible(podId);
    return;
  }
  if (ws.locked || ws.rootError) renderWorkspacePaneIfVisible(podId);
  else renderWorkspaceTreeIfVisible(podId);
}

function syncWorkspacePane() {
  applyWorkspaceLayout();
  const pod = selectedPod();
  const pane = $("#workspace-pane");
  if (!pane || !pod) return;
  if (pane.hidden) return;
  if (activeWorkspaceView() === "preview") {
    syncPodPreviewPane(pod);
    return;
  }
  if (isWorkspaceTerminalVisible()) {
    syncTerminalPane(pod);
  }
  if (!isWorkspaceFilesVisible()) return;
  const ws = getWsState(pod.id);
  const podLocked = isPodLocked(pod);
  if (podLocked) {
    cancelWorkspaceAutoRefresh(ws);
    if (ws.filePath || ws.dirPath || ws.file || ws.anchor || ws._needsTargetScroll || ws.showTreeInCompactViewer) {
      closeWorkspaceFile(ws);
    }
    ws.dirEntries.clear();
    ws.dirErrors.clear();
    ws.loadingDirs.clear();
    ws.locked = true;
    ws.hydratedTree = false;
    ws.hydratingTree = false;
    ws.pendingTarget = null;
    ws._revealPath = null;
    const host = workspaceFilesHost();
    const sig = wsSignature(pod, ws);
    if (host && host.dataset.podId === pod.id && host.dataset.signature === sig && host.innerHTML !== "") {
      return;
    }
    renderWorkspacePane(pod, ws);
    return;
  }
  if (ws.pendingTarget) {
    const t = ws.pendingTarget;
    ws.pendingTarget = null;
    openWorkspaceTarget(pod.id, t.path, {
      startLine: t.startLine,
      endLine: t.endLine,
      anchor: t.anchor || "",
      isDir: t.isDir,
      reveal: true,
    });
    return;
  }
  // If an encrypted Pod was just unlocked, clear the stale locked error and reload.
  if (ws.locked && !ws.hydratingTree) {
    ws.locked = false;
    ws.rootError = "";
    void hydrateWorkspaceTree(pod.id, { force: true });
    return;
  }
  if (!ws.hydratedTree && !ws.hydratingTree) {
    cancelWorkspaceAutoRefresh(ws);
    void hydrateWorkspaceTree(pod.id);
    return;
  }
  if (!isDemoMode() && (ws.autoRefreshWildcard || ws.autoRefreshPaths.size > 0) && !ws.autoRefreshTimer && !ws.autoRefreshing) {
    void flushWorkspaceAutoRefresh(pod.id);
  }
  const host = workspaceFilesHost();
  const sig = wsSignature(pod, ws);
  if (host && host.dataset.podId === pod.id && host.dataset.signature === sig && host.innerHTML !== "") {
    return; // preserve scroll position, image preview, and text selection across chat updates
  }
  renderWorkspacePane(pod, ws);
}

function setWorkspaceView(view, opts = {}) {
  if (isNarrowWorkspace()) {
    setMobileActivePane(view === "files" || view === "terminal" || view === "preview" ? view : "chat", { skipLayout: true });
  } else if (view === "hidden") {
    state.workspaceView = "hidden";
    persistWorkspaceView();
  } else if (view === "preview") {
    if (!state.podPreviewEnabled) return;
    state.workspaceView = !opts.force && activeWorkspaceView() === "preview" ? "hidden" : "preview";
    persistWorkspaceView();
  } else if (view === "split") {
    state.workspaceView = canSplitWorkspace() ? "split" : state.workspacePrimaryPane || "files";
    persistWorkspaceView();
  } else if (view === "files" || view === "terminal") {
    const eff = activeWorkspaceView();
    const filesOn = eff === "files" || eff === "split";
    const termOn = eff === "terminal" || eff === "split";
    const canSplit = canSplitWorkspace();
    if (opts.force) {
      state.workspacePrimaryPane = view;
      persistWorkspacePrimaryPane();
      if (canSplit) {
        const nextFiles = view === "files" ? true : filesOn;
        const nextTerm = view === "terminal" ? true : termOn;
        state.workspaceView = nextFiles && nextTerm ? "split" : nextFiles ? "files" : "terminal";
      } else {
        state.workspaceView = view;
      }
    } else if (canSplit) {
      const nextFiles = view === "files" ? !filesOn : filesOn;
      const nextTerm = view === "terminal" ? !termOn : termOn;
      if (view === "files" && nextFiles) state.workspacePrimaryPane = "files";
      else if (view === "terminal" && nextTerm) state.workspacePrimaryPane = "terminal";
      else if (nextFiles) state.workspacePrimaryPane = "files";
      else if (nextTerm) state.workspacePrimaryPane = "terminal";
      persistWorkspacePrimaryPane();
      state.workspaceView = nextFiles && nextTerm ? "split" : nextFiles ? "files" : nextTerm ? "terminal" : "hidden";
    } else {
      if (eff === view) {
        state.workspaceView = "hidden";
      } else {
        state.workspaceView = view;
        state.workspacePrimaryPane = view;
        persistWorkspacePrimaryPane();
      }
    }
    persistWorkspaceView();
  }
  applyWorkspaceLayout();
  syncWorkspacePane();
  if (selectedBot()) updateThreadHead(selectedBot());
}

function toggleWorkspaceSplitOrientation() {
  if (!canFlipSplitOrientation()) return;
  const cur = effectiveSplitOrientation();
  state.workspaceSplitOrientation = cur === "vertical" ? "horizontal" : "vertical";
  persistWorkspaceSplitOrientation();
  applyWorkspaceLayout();
  syncWorkspacePane();
  requestAnimationFrame(fitActiveTerminal);
}

function ensureWorkspaceFilesOpen() {
  state.workspacePrimaryPane = "files";
  persistWorkspacePrimaryPane();
  if (state.workspaceView === "files" || state.workspaceView === "split") return;
  if (state.workspaceView === "terminal" && canSplitWorkspace()) {
    state.workspaceView = "split";
  } else {
    state.workspaceView = "files";
  }
  persistWorkspaceView();
}

function closeWorkspaceFile(ws) {
  ws._loadReqId = (ws._loadReqId || 0) + 1;
  ws.dirPath = "";
  ws.filePath = "";
  ws.file = null;
  ws.fileLoading = false;
  ws.fileError = "";
  ws.fileDeleted = false;
  ws._openFileModTime = "";
  ws.editorDirty = false;
  ws.dirtyNoticeSig = "";
  ws.mdView = "rendered";
  ws.startLine = 0;
  ws.endLine = 0;
  ws.anchor = "";
  ws._needsTargetScroll = false;
  ws.showTreeInCompactViewer = false;
  ws._openedFileFromTree = false;
  ws._enteredGalleryFromTree = false;
}

function pathDepth(p) {
  return String(p || "").split("/").filter(Boolean).length;
}

function openWorkspaceTarget(podId, targetPath, opts = {}) {
  if (!podId) return;
  const p = normalizeWorkspaceDirPath(targetPath || "/workspace");
  const narrow = isNarrowWorkspace();
  const wasInFiles = narrow && state.mobileActivePane === "files";
  if (narrow) {
    if (opts.reveal) {
      setMobileActivePane("files", { skipLayout: true });
    }
  } else {
    ensureWorkspaceFilesOpen();
  }
  const ws = getWsState(podId);
  const prevDir = ws.dirPath;
  const prevFile = ws.filePath;
  const prevWasTree = !prevFile && !prevDir;
  const prevEnteredGalleryFromTree = Boolean(ws._enteredGalleryFromTree);
  const wasShowingCompactTree = Boolean(ws.showTreeInCompactViewer);
  const isDir = Boolean(opts.isDir) || p === "/workspace";

  // Auto-expand every ancestor so the target row is visible in the tree.
  const dirs = [];
  let cur = isDir ? p : parentDir(p);
  while (cur && cur !== "/workspace") {
    dirs.push(cur);
    cur = parentDir(cur);
  }
  for (const d of dirs) ws.openDirs.add(d);
  persistOpenDirsForPod(podId, ws.openDirs);

  void hydrateWorkspaceTree(podId, { force: false });
  for (const d of dirs) void ensureWorkspaceDir(podId, d);

  ws._revealPath = p;
  ws.showTreeInCompactViewer = false;
  applyWorkspaceLayout();
  if (isDir) {
    closeWorkspaceFile(ws);
    ws.dirPath = p;
    ws._enteredGalleryFromTree = prevWasTree ? p !== "/workspace" : prevEnteredGalleryFromTree;
    if (wasInFiles && !opts.fromBack) {
      if (prevFile) {
        // Jumping from a file viewer (or its compact tree overlay) to an ancestor directory.
        const stepsUp = Math.max(1, pathDepth(prevFile) - pathDepth(p)) + (wasShowingCompactTree ? 1 : 0);
        popMobileWsLayers(stepsUp);
      } else if (prevWasTree) {
        pushMobileBackLayer("ws");
      } else if (p !== prevDir) {
        const diff = pathDepth(p) - pathDepth(prevDir) - (wasShowingCompactTree ? 1 : 0);
        if (diff > 0) pushMobileBackLayer("ws");
        else if (diff < 0) popMobileWsLayers(-diff);
      } else if (wasShowingCompactTree) {
        popMobileWsLayers(1);
      }
    }
    if (!ws.dirEntries.has(p)) void ensureWorkspaceDir(podId, p);
    renderWorkspacePaneIfVisible(podId);
  } else {
    if (p !== prevFile) {
      ws._openedFileFromTree = prevWasTree;
      ws._enteredGalleryFromTree = prevWasTree ? false : prevEnteredGalleryFromTree;
    }
    if (wasInFiles && !opts.fromBack) {
      if (p === prevFile) {
        if (wasShowingCompactTree) popMobileWsLayers(1);
      } else if (!wasShowingCompactTree) {
        pushMobileBackLayer("ws");
      }
    }
    loadWorkspaceFile(podId, p, {
      startLine: opts.startLine || 0,
      endLine: opts.endLine || opts.startLine || 0,
      anchor: opts.anchor || "",
    });
  }
  if (selectedBot()) updateThreadHead(selectedBot());
}

function openWorkspaceDirectory(podId, dirPath, opts = {}) {
  if (!podId) return;
  const normalized = normalizeWorkspaceDirPath(dirPath || "/workspace");
  const narrow = isNarrowWorkspace();
  const wasInFiles = narrow && state.mobileActivePane === "files";
  if (narrow) {
    setMobileActivePane("files", { skipLayout: true });
  } else {
    ensureWorkspaceFilesOpen();
  }
  const ws = getWsState(podId);
  const prevDir = ws.dirPath;
  const prevFile = ws.filePath;
  const prevWasTree = !prevFile && !prevDir;
  const prevEnteredGalleryFromTree = Boolean(ws._enteredGalleryFromTree);
  const wasShowingCompactTree = Boolean(ws.showTreeInCompactViewer);
  closeWorkspaceFile(ws);
  ws.dirPath = normalized;
  ws._enteredGalleryFromTree = opts.preserveGalleryOrigin
    ? prevEnteredGalleryFromTree
    : prevWasTree
      ? normalized !== "/workspace"
      : prevEnteredGalleryFromTree;
  if (wasInFiles && !opts.fromBack) {
    if (prevFile) {
      const stepsUp = Math.max(1, pathDepth(prevFile) - pathDepth(normalized)) + (wasShowingCompactTree ? 1 : 0);
      popMobileWsLayers(stepsUp);
    } else if (prevWasTree) {
      pushMobileBackLayer("ws");
    } else if (normalized !== prevDir) {
      const diff = pathDepth(normalized) - pathDepth(prevDir) - (wasShowingCompactTree ? 1 : 0);
      if (diff > 0) pushMobileBackLayer("ws");
      else if (diff < 0) popMobileWsLayers(-diff);
    } else if (wasShowingCompactTree) {
      popMobileWsLayers(1);
    }
  }
  const dirs = [];
  let cur = parentDir(normalized);
  while (cur && cur !== "/workspace") {
    dirs.push(cur);
    cur = parentDir(cur);
  }
  for (const d of dirs) ws.openDirs.add(d);
  persistOpenDirsForPod(podId, ws.openDirs);
  if (!ws.dirEntries.has(normalized)) void ensureWorkspaceDir(podId, normalized);
  applyWorkspaceLayout();
  renderWorkspacePaneIfVisible(podId);
  if (selectedBot()) updateThreadHead(selectedBot());
}

// Step backward one level inside the narrow/phone Files browser (compact tree
// overlay -> file viewer -> parent directory -> workspace tree). Returns true
// when consumed inside Files, or false when already at the Files root so Back
// should return to the Chat log.
function stepBackInMobileFiles() {
  const pod = selectedPod();
  if (!pod) return false;
  const ws = getWsState(pod.id);
  if (!ws) return false;
  if (ws.showTreeInCompactViewer) {
    ws.showTreeInCompactViewer = false;
    const pane = $("#workspace-pane");
    if (pane) applyWorkspacePaneClasses(pane, pod, ws);
    renderWorkspaceTreeIfVisible(pod.id);
    const host = workspaceFilesHost();
    if (host) flushPendingViewerTargetScroll(host, ws);
    return true;
  }
  if (ws.filePath) {
    const fromTree = Boolean(ws._openedFileFromTree);
    const parent = parentDir(ws.filePath);
    if (fromTree) {
      closeWorkspaceFile(ws);
      renderWorkspacePaneIfVisible(pod.id);
    } else {
      openWorkspaceDirectory(pod.id, parent, { preserveGalleryOrigin: true, fromBack: true });
    }
    return true;
  }
  if (ws.dirPath) {
    const parent = parentDir(ws.dirPath);
    if (ws.dirPath === "/workspace" || (parent === "/workspace" && ws._enteredGalleryFromTree)) {
      closeWorkspaceFile(ws);
      renderWorkspacePaneIfVisible(pod.id);
    } else {
      openWorkspaceDirectory(pod.id, parent, { preserveGalleryOrigin: true, fromBack: true });
    }
    return true;
  }
  return false;
}

async function fetchWorkspaceDir(podId, dirPath) {
  const res = await api(`/api/pods/${encodeURIComponent(podId)}/workspace/list?path=${encodeURIComponent(dirPath)}`);
  return Array.isArray(res && res.entries) ? res.entries : [];
}

function filterInternalEntries(entries) {
  return (entries || []).filter((e) => e.path !== "/workspace/.ratchet");
}

async function hydrateWorkspaceTree(podId, opts = {}) {
  const pod = state.pods.find((p) => p.id === podId);
  const ws = getWsState(podId);
  if (ws.hydratingTree) return;
  if (ws.hydratedTree && !opts.force) {
    renderWorkspacePaneIfVisible(podId);
    return;
  }
  cancelWorkspaceAutoRefresh(ws);
  ws.hydratingTree = true;
  ws.locked = false;
  ws.rootError = "";
  renderWorkspaceTreeIfVisible(podId);

  const dirs = ["/workspace", ...ws.openDirs];
  const unique = [...new Set(dirs)];
  const results = await Promise.allSettled(unique.map((d) => fetchWorkspaceDir(podId, d)));

  for (let i = 0; i < unique.length; i++) {
    const dirPath = unique[i];
    const r = results[i];
    if (r.status === "fulfilled") {
      ws.dirEntries.set(dirPath, filterInternalEntries(r.value));
      ws.dirErrors.delete(dirPath);
    } else {
      const msg = r.reason && (r.reason.message || String(r.reason)) || "error";
      if (dirPath === "/workspace") {
        if (isPodLocked(pod) || /423|locked/i.test(msg)) ws.locked = true;
        else ws.rootError = msg;
        ws.dirEntries.delete("/workspace");
      } else if (/423|locked/i.test(msg)) {
        ws.locked = true;
      } else if (/404|not found/i.test(msg)) {
        // Folder was deleted since last session: prune it and descendants.
        pruneOpenDir(ws, dirPath);
        persistOpenDirsForPod(podId, ws.openDirs);
      } else {
        ws.dirErrors.set(dirPath, msg);
      }
    }
  }

  ws.hydratingTree = false;
  ws.hydratedTree = true;
  renderWorkspaceAfterMutation(podId);
  if (!ws.locked && !isPodLocked(pod) && (ws.autoRefreshWildcard || ws.autoRefreshPaths.size > 0) && !ws.autoRefreshTimer && isWorkspaceFilesVisibleForPod(podId)) {
    ws.autoRefreshTimer = setTimeout(() => {
      ws.autoRefreshTimer = 0;
      void flushWorkspaceAutoRefresh(podId);
    }, WORKSPACE_AUTOREFRESH_DEBOUNCE_MS);
  }
}

async function ensureWorkspaceDir(podId, dirPath) {
  const pod = state.pods.find((p) => p.id === podId);
  const ws = getWsState(podId);
  const normalized = normalizeWorkspaceDirPath(dirPath);
  if (normalized === "/workspace") {
    if (!ws.dirEntries.has("/workspace") && !ws.hydratingTree) void hydrateWorkspaceTree(podId, { force: false });
    return;
  }
  if (ws.dirEntries.has(normalized) || ws.loadingDirs.has(normalized)) return;
  ws.loadingDirs.add(normalized);
  renderWorkspaceTreeIfVisible(podId);
  try {
    const entries = await fetchWorkspaceDir(podId, normalized);
    ws.dirEntries.set(normalized, filterInternalEntries(entries));
    ws.dirErrors.delete(normalized);
  } catch (e) {
    const msg = e.message || String(e);
    if (/423|locked/i.test(msg)) ws.locked = true;
    else if (/404|not found/i.test(msg)) {
      pruneOpenDir(ws, normalized);
      persistOpenDirsForPod(podId, ws.openDirs);
    } else {
      ws.dirErrors.set(normalized, msg);
    }
  } finally {
    ws.loadingDirs.delete(normalized);
  }
  renderWorkspaceAfterMutation(podId);
}

async function toggleWorkspaceFolder(podId, dirPath) {
  const ws = getWsState(podId);
  const normalized = normalizeWorkspaceDirPath(dirPath);
  if (ws.openDirs.has(normalized)) {
    ws.openDirs.delete(normalized);
    persistOpenDirsForPod(podId, ws.openDirs);
    renderWorkspaceTreeIfVisible(podId);
    return;
  }
  ws.openDirs.add(normalized);
  persistOpenDirsForPod(podId, ws.openDirs);
  if (ws.dirEntries.has(normalized)) {
    renderWorkspaceTreeIfVisible(podId);
    return;
  }
  await ensureWorkspaceDir(podId, normalized);
}

function collapseAllWorkspaceFolders(podId) {
  const ws = getWsState(podId);
  ws.openDirs.clear();
  persistOpenDirsForPod(podId, ws.openDirs);
  renderWorkspaceTreeIfVisible(podId);
}

function applyViewerRetargetInPlace(podId) {
  const pod = state.pods.find((p) => p.id === podId);
  const selPod = selectedPod();
  const pane = $("#workspace-pane");
  if (!pod || !selPod || selPod.id !== podId || !pane || pane.hidden || !isWorkspaceFilesVisible()) {
    return false;
  }
  const host = workspaceFilesHost();
  const ws = getWsState(podId);
  if (!host || host.dataset.podId !== podId || !host.querySelector(".ws-viewer-col") || !ws.file) {
    return false;
  }
  const isSvg = Boolean(
    ws.file.kind === "image" &&
      ws.file.content != null &&
      /\.svg$/i.test(ws.file.name || ws.file.path || "")
  );
  const wantMdRendered = ws.file.kind === "markdown" && ws.mdView === "rendered";
  const wantCodeLines =
    ws.file.kind === "text" || ((ws.file.kind === "markdown" || isSvg) && ws.mdView === "raw");
  if (wantMdRendered) {
    if (!host.querySelector(".ws-md-rendered")) return false;
  } else if (wantCodeLines) {
    if (!host.querySelector(".fv-lines")) return false;
  } else {
    return false;
  }
  applyWorkspacePaneClasses(pane, pod, ws);
  if (!ws.showTreeInCompactViewer && host.querySelector(".ws-tree-preview-btn")) {
    renderWorkspaceTree(pod, ws);
  }
  host.dataset.signature = wsSignature(pod, ws);
  host.querySelectorAll(".fv-line").forEach((line) => {
    const ln = parseInt(line.id.slice("fv-line-".length), 10);
    const hl = ws.startLine > 0 && ln >= ws.startLine && ln <= (ws.endLine || ws.startLine);
    line.classList.toggle("highlighted", hl);
  });
  updateFileToolbarBadge(host, ws);
  revealWorkspacePath(host, ws);
  flushPendingViewerTargetScroll(host, ws);
  return true;
}

async function loadWorkspaceFile(podId, filePath, opts = {}) {
  const pod = state.pods.find((x) => x.id === podId);
  const ws = getWsState(podId);
  const reqId = (ws._loadReqId = (ws._loadReqId || 0) + 1);
  const startLine = opts.startLine || 0;
  const endLine = opts.endLine || startLine || 0;
  const anchor = normalizeAnchorInput(opts.anchor || "");
  const prevMdView = ws.mdView;
  const sameOpenFile =
    !opts.forceReload &&
    ws.filePath === filePath &&
    Boolean(ws.file) &&
    !ws.fileLoading &&
    !ws.fileError &&
    !ws.fileDeleted;

  ws.dirPath = "";
  ws.filePath = filePath;
  if (!opts.preserveCompactTree) ws.showTreeInCompactViewer = false;
  ws.startLine = startLine;
  ws.endLine = endLine;
  ws.anchor = anchor;
  if (opts.mdView) ws.mdView = opts.mdView;
  else if (anchor) ws.mdView = "rendered";
  else if (startLine > 0) ws.mdView = "raw";
  else ws.mdView = "rendered";
  ws._needsTargetScroll = Boolean(anchor || startLine > 0);
  ws.fileError = "";
  ws.fileDeleted = false;
  ws.editorDirty = false;
  ws.dirtyNoticeSig = "";
  ws.fileCacheBust = Date.now();
  ws.locked = false;
  const parentEntries = ws.dirEntries.get(parentDir(filePath));
  const dirEnt = parentEntries ? parentEntries.find((e) => e.path === filePath) : null;
  ws._openFileModTime = (dirEnt && dirEnt.mod_time) || "";

  if (!sameOpenFile) {
    ws.fileLoading = true;
    ws.file = null;
    renderWorkspacePaneIfVisible(podId);
  }

  try {
    const res = await api(`/api/pods/${encodeURIComponent(podId)}/workspace/view?path=${encodeURIComponent(filePath)}`);
    if (reqId !== ws._loadReqId || ws.filePath !== filePath || isPodLocked(pod)) return;
    const unchanged = sameOpenFile && ws.file && workspacePreviewUnchanged(ws.file, res);
    ws.file = res;
    ws.fileLoading = false;
    ws._needsTargetScroll = Boolean(anchor || startLine > 0);
    if (unchanged && ws.mdView === prevMdView && applyViewerRetargetInPlace(podId)) {
      return;
    }
  } catch (e) {
    if (reqId !== ws._loadReqId || ws.filePath !== filePath) return;
    const msg = e.message || String(e);
    ws.fileLoading = false;
    if (/directory/i.test(msg) || /400/.test(msg)) {
      // `path` was actually a directory — open it in the tree instead.
      closeWorkspaceFile(ws);
      openWorkspaceTarget(podId, filePath, { isDir: true });
      return;
    }
    ws.file = null;
    ws.fileError = msg;
    ws.locked = isPodLocked(pod) || /423|locked/i.test(msg);
  }
  renderWorkspacePaneIfVisible(podId);
}

// ---- Debounced event-driven workspace auto-refresh -------------------------

function isWorkspaceFilesVisibleForPod(podId) {
  const selPod = selectedPod();
  if (!selPod || selPod.id !== podId) return false;
  const pane = $("#workspace-pane");
  if (!pane || pane.hidden) return false;
  return isWorkspaceFilesVisible();
}

function workspaceEntriesSignature(entries) {
  if (!Array.isArray(entries)) return "";
  return entries
    .map((e) => `${e.is_dir ? (e.empty ? "de" : "d") : "f"}:${e.path}:${e.size || 0}:${e.mod_time || ""}`)
    .join("|");
}

function pathsAffectDirectory(changedPaths, dirPath) {
  if (dirPath === "/workspace") return true;
  for (const p of changedPaths) {
    if (p === dirPath || parentDir(p) === dirPath || p.startsWith(dirPath + "/") || dirPath.startsWith(p + "/")) {
      return true;
    }
  }
  return false;
}

function pathsAffectFile(changedPaths, filePath) {
  for (const p of changedPaths) {
    if (p === filePath || filePath.startsWith(p + "/") || p.startsWith(filePath + "/")) {
      return true;
    }
  }
  return false;
}

function workspacePreviewUnchanged(prevFile, nextFile) {
  if (!prevFile || !nextFile) return false;
  if (prevFile.path !== nextFile.path) return false;
  if (prevFile.kind !== nextFile.kind) return false;
  if (prevFile.mime !== nextFile.mime) return false;
  if (prevFile.total_size !== nextFile.total_size) return false;
  if (Boolean(prevFile.truncated) !== Boolean(nextFile.truncated)) return false;
  if ((prevFile.content ?? "") !== (nextFile.content ?? "")) return false;
  if ((prevFile.content_hash || "") !== (nextFile.content_hash || "")) return false;
  return true;
}

// Detect unsaved edits in any inline file editor mounted inside .ws-viewer-col
// (via explicit ws.editorDirty state or dirty DOM editor controls) so background
// workspace changes never clobber user work in progress.
function isWorkspacePreviewDirty(ws, host) {
  if (!ws) return false;
  if (ws.editorDirty || ws.dirty || (ws.editor && ws.editor.dirty)) return true;
  const root = host || workspaceFilesHost();
  if (!root) return false;
  const col = root.querySelector(".ws-viewer-col");
  if (!col) return false;
  if (col.dataset.dirty === "true" || col.querySelector("[data-editor-dirty='true'], .ws-editor-dirty, .is-dirty")) {
    return true;
  }
  const editable = col.querySelector("textarea, [contenteditable='true']");
  if (editable) {
    if (editable.dataset.dirty === "true") return true;
    if (editable.tagName === "TEXTAREA" && editable.defaultValue !== undefined && editable.value !== editable.defaultValue) {
      return true;
    }
  }
  return false;
}

function showWorkspaceDirtyDiskNotice(ws, message) {
  toast(message, "warn");
  const host = workspaceFilesHost();
  const col = host && host.querySelector(".ws-viewer-col");
  if (!col) return;
  let banner = col.querySelector(".ws-dirty-disk-notice");
  if (!banner) {
    banner = document.createElement("div");
    banner.className = "fv-truncated-banner ws-dirty-disk-notice";
    const header = col.querySelector(".ws-viewer-header");
    if (header) header.insertAdjacentElement("afterend", banner);
    else col.prepend(banner);
  }
  banner.textContent = message;
}

function extractWorkspacePathFromFilesURL(podId, rawUrl) {
  const s = String(rawUrl || "");
  const prefix = `/api/pods/${encodeURIComponent(podId)}/files?`;
  if (!s.startsWith(prefix)) return "";
  try {
    const q = new URLSearchParams(s.slice(prefix.length));
    return normalizeWorkspaceDirPath(q.get("path") || "");
  } catch {
    return "";
  }
}

function withBustedMediaURL(rawUrl, stamp) {
  const s = String(rawUrl || "");
  const qIdx = s.indexOf("?");
  if (qIdx < 0) return `${s}?v=${stamp}`;
  const base = s.slice(0, qIdx);
  const params = new URLSearchParams(s.slice(qIdx + 1));
  params.set("v", String(stamp));
  return `${base}?${params.toString()}`;
}

// Bust browser cache on embedded workspace images / media inside a rendered
// Markdown preview (and open lightbox) when referenced assets mutate on disk.
function refreshEmbeddedWorkspaceMediaInViewer(pod, ws, wildcard, changedPaths) {
  const stamp = Date.now();
  const host = isWorkspaceFilesVisibleForPod(pod.id) ? workspaceFilesHost() : null;
  const col = host && host.querySelector(".ws-viewer-col");
  if (col) {
    for (const media of [...col.querySelectorAll(".ws-md-rendered img, audio, video")]) {
      const src = media.getAttribute("src") || "";
      const mediaPath = extractWorkspacePathFromFilesURL(pod.id, src);
      if (!mediaPath) continue;
      if (!wildcard && !pathsAffectFile(changedPaths, mediaPath)) continue;
      const nextSrc = withBustedMediaURL(src, stamp);
      media.setAttribute("src", nextSrc);
      if (typeof media.load === "function") {
        try {
          media.load();
        } catch {
          /* ignore */
        }
      }
    }
  }
  const lbImg = $("#modal-root .lightbox-stage img");
  if (lbImg) {
    const lbSrc = lbImg.getAttribute("src") || "";
    const lbPath = extractWorkspacePathFromFilesURL(pod.id, lbSrc);
    if (lbPath && (wildcard || pathsAffectFile(changedPaths, lbPath))) {
      lbImg.setAttribute("src", withBustedMediaURL(lbSrc, stamp));
    }
  }
}

function handlePreviewFileDeletedOnDisk(pod, ws, openPath) {
  if (ws.filePath !== openPath) return;
  if (isWorkspacePreviewDirty(ws)) {
    const sig = "deleted:" + openPath;
    if (ws.dirtyNoticeSig !== sig) {
      ws.dirtyNoticeSig = sig;
      const label = openPath.split("/").filter(Boolean).pop() || openPath;
      showWorkspaceDirtyDiskNotice(ws, `${label} was deleted on disk — your unsaved edits were preserved.`);
    }
    return;
  }
  if (ws.fileDeleted && !ws.file && !ws.fileError) return;
  ws.file = null;
  ws.fileLoading = false;
  ws.fileError = "";
  ws.fileDeleted = true;
  ws._openFileModTime = "";
  renderWorkspaceViewerIfVisible(pod.id, { preserveScroll: false });
}

async function refreshOpenWorkspacePreview(pod, ws, openPath, wildcard, changedPaths) {
  const matchesOpen = wildcard || pathsAffectFile(changedPaths, openPath);
  if (!matchesOpen) {
    if (ws.file && ws.file.kind === "markdown" && ws.mdView === "rendered") {
      refreshEmbeddedWorkspaceMediaInViewer(pod, ws, false, changedPaths);
    }
    return;
  }

  const parent = parentDir(openPath);
  if (ws.dirEntries.has(parent)) {
    const ent = (ws.dirEntries.get(parent) || []).find((e) => e.path === openPath);
    if (!ent) {
      handlePreviewFileDeletedOnDisk(pod, ws, openPath);
      return;
    }
  } else if (ws.fileDeleted && wildcard) {
    // Avoid repeated 404 fetches on unrelated wildcard bash turns while a deep
    // deleted path's top-level ancestor remains absent.
    const rootEntries = ws.dirEntries.get("/workspace");
    if (rootEntries && openPath.startsWith("/workspace/")) {
      const topSeg = "/workspace/" + openPath.slice("/workspace/".length).split("/")[0];
      if (!rootEntries.some((e) => e.path === topSeg)) {
        return;
      }
    }
  }

  let nextFile;
  try {
    nextFile = await api(`/api/pods/${encodeURIComponent(pod.id)}/workspace/view?path=${encodeURIComponent(openPath)}`);
  } catch (e) {
    if (ws.filePath !== openPath || ws.fileLoading) return;
    const status = e && e.status;
    const msg = (e && (e.message || String(e))) || "error";
    if (status === 423 || isPodLocked(pod) || /423|locked/i.test(msg)) {
      ws.locked = true;
      cancelWorkspaceAutoRefresh(ws);
      renderWorkspacePaneIfVisible(pod.id);
      return;
    }
    if (status === 404 || /404|not found/i.test(msg)) {
      handlePreviewFileDeletedOnDisk(pod, ws, openPath);
      return;
    }
    if ((status === 400 || /directory/i.test(msg)) && !isWorkspacePreviewDirty(ws)) {
      closeWorkspaceFile(ws);
      openWorkspaceTarget(pod.id, openPath, { isDir: true });
      return;
    }
    if (!ws.file && !ws.fileDeleted) {
      ws.fileError = msg;
      renderWorkspaceViewerIfVisible(pod.id, { preserveScroll: true });
    }
    return;
  }

  if (ws.filePath !== openPath || ws.fileLoading || isPodLocked(pod)) return;

  const parentEntries = ws.dirEntries.get(parent);
  const dirEnt = parentEntries ? parentEntries.find((e) => e.path === openPath) : null;
  const nextMtime = (dirEnt && dirEnt.mod_time) || "";
  const prevMtime = ws._openFileModTime || "";
  const mtimeChanged = Boolean(nextMtime && prevMtime && nextMtime !== prevMtime);
  if (nextMtime) ws._openFileModTime = nextMtime;

  const isRasterImage = nextFile.kind === "image" && !/\.svg$/i.test(nextFile.name || nextFile.path || "");
  const unchanged = !ws.fileDeleted && workspacePreviewUnchanged(ws.file, nextFile) && !mtimeChanged;
  if (unchanged && (wildcard || (!isRasterImage && !nextFile.truncated))) {
    if (ws.file && ws.file.kind === "markdown" && ws.mdView === "rendered") {
      refreshEmbeddedWorkspaceMediaInViewer(pod, ws, wildcard, changedPaths);
    }
    return;
  }

  if (isWorkspacePreviewDirty(ws)) {
    const sig = `${nextFile.content_hash || ""}:${nextFile.total_size}:${fastStringHash(nextFile.content)}:${nextMtime}`;
    if (ws.dirtyNoticeSig !== sig) {
      ws.dirtyNoticeSig = sig;
      const label = nextFile.name || openPath.split("/").filter(Boolean).pop() || openPath;
      showWorkspaceDirtyDiskNotice(ws, `${label} changed on disk — your unsaved edits were preserved.`);
    }
    return;
  }

  const prevWasRaster =
    !ws.fileDeleted &&
    Boolean(ws.file) &&
    ws.file.kind === "image" &&
    !/\.svg$/i.test(ws.file.name || ws.file.path || "");

  ws.file = nextFile;
  ws.fileError = "";
  ws.fileDeleted = false;
  ws.dirtyNoticeSig = "";
  ws.fileCacheBust = Date.now();

  // In-place cache-busted swap for raster image previews avoids tearing down the
  // <img> element (no blank flash while decoding) and preserves pan/scroll.
  const host = workspaceFilesHost();
  const imgEl = prevWasRaster && isRasterImage && host && isWorkspaceFilesVisibleForPod(pod.id)
    ? host.querySelector(".ws-viewer-col .ws-preview-img")
    : null;
  if (imgEl) {
    const newSrc = workspaceImagePreviewURL(nextFile, ws);
    imgEl.src = newSrc;
    imgEl.dataset.src = newSrc;
    const capEl = host.querySelector(".ws-viewer-col .ws-image-caption");
    if (capEl) capEl.textContent = `${nextFile.name || nextFile.path} · ${fmtBytes(nextFile.total_size)}`;
    const sizeEl = host.querySelector(".ws-viewer-col .ws-file-size");
    if (sizeEl) sizeEl.textContent = fmtBytes(nextFile.total_size);
    host.dataset.signature = wsSignature(pod, ws);
    refreshEmbeddedWorkspaceMediaInViewer(pod, ws, false, [openPath]);
    return;
  }

  renderWorkspaceViewerIfVisible(pod.id, { preserveScroll: true });
  refreshEmbeddedWorkspaceMediaInViewer(pod, ws, false, [openPath]);
}

async function flushWorkspaceAutoRefresh(podId) {
  if (!podId || isDemoMode()) return;
  const pod = state.pods.find((p) => p.id === podId);
  const ws = state.workspaceByPod.get(podId);
  if (!pod || !ws || isPodLocked(pod) || ws.locked) {
    if (ws) cancelWorkspaceAutoRefresh(ws);
    return;
  }
  if (!isWorkspaceFilesVisibleForPod(podId)) return;
  if (ws.autoRefreshing || ws.hydratingTree || activeWsPathDrag || (ws.uploadStatus && ws.uploadStatus.active)) {
    if ((ws.autoRefreshWildcard || ws.autoRefreshPaths.size > 0) && !ws.autoRefreshTimer && isWorkspaceFilesVisibleForPod(podId)) {
      ws.autoRefreshTimer = setTimeout(() => {
        ws.autoRefreshTimer = 0;
        void flushWorkspaceAutoRefresh(podId);
      }, WORKSPACE_AUTOREFRESH_DEBOUNCE_MS);
    }
    return;
  }
  if (!ws.autoRefreshWildcard && ws.autoRefreshPaths.size === 0) return;

  const wildcard = ws.autoRefreshWildcard;
  const changedPaths = [...ws.autoRefreshPaths];
  ws.autoRefreshWildcard = false;
  ws.autoRefreshPaths.clear();
  ws.autoRefreshing = true;

  try {
    const visibleDirs = new Set(["/workspace", ...ws.openDirs]);
    if (ws.dirPath) visibleDirs.add(ws.dirPath);
    if (ws.filePath) {
      const fpParent = parentDir(ws.filePath);
      if (ws.dirEntries.has(fpParent)) visibleDirs.add(fpParent);
    }

    const dirsToRefresh = [...visibleDirs].filter((d) =>
      wildcard ? true : pathsAffectDirectory(changedPaths, d)
    );

    // Drop stale cached listings for collapsed folders not fetched in this pass
    // so re-expanding them later loads fresh entries and `(empty)` badges update.
    for (const cachedDir of [...ws.dirEntries.keys()]) {
      if (visibleDirs.has(cachedDir)) continue;
      if (wildcard || pathsAffectDirectory(changedPaths, cachedDir)) {
        ws.dirEntries.delete(cachedDir);
        ws.dirErrors.delete(cachedDir);
      }
    }

    let treeChanged = false;
    let activeDirGalleryChanged = false;

    if (dirsToRefresh.length > 0) {
      const results = await Promise.allSettled(dirsToRefresh.map((d) => fetchWorkspaceDir(podId, d)));
      if (isPodLocked(pod)) {
        cancelWorkspaceAutoRefresh(ws);
        return;
      }
      for (let i = 0; i < dirsToRefresh.length; i++) {
        const dirPath = dirsToRefresh[i];
        const r = results[i];
        if (r.status === "fulfilled") {
          const nextEntries = filterInternalEntries(r.value);
          const prevEntries = ws.dirEntries.get(dirPath);
          if (
            !prevEntries ||
            ws.dirErrors.has(dirPath) ||
            workspaceEntriesSignature(prevEntries) !== workspaceEntriesSignature(nextEntries)
          ) {
            ws.dirEntries.set(dirPath, nextEntries);
            ws.dirErrors.delete(dirPath);
            treeChanged = true;
            if (ws.dirPath === dirPath) activeDirGalleryChanged = true;
          }
          if (ws.rootError && dirPath === "/workspace") {
            ws.rootError = "";
            treeChanged = true;
          }
        } else {
          const err = r.reason;
          const status = err && err.status;
          const msg = (err && (err.message || String(err))) || "error";
          if (status === 423 || isPodLocked(pod) || /423|locked/i.test(msg)) {
            ws.locked = true;
            cancelWorkspaceAutoRefresh(ws);
            renderWorkspacePaneIfVisible(podId);
            return;
          }
          if (status === 404 || /404|not found/i.test(msg)) {
            if (dirPath !== "/workspace") {
              const hadDir = ws.openDirs.has(dirPath) || ws.dirEntries.has(dirPath);
              pruneOpenDir(ws, dirPath);
              persistOpenDirsForPod(podId, ws.openDirs);
              if (hadDir) treeChanged = true;
              if (ws.dirPath === dirPath || ws.dirPath.startsWith(dirPath + "/")) {
                ws.dirPath = "/workspace";
                activeDirGalleryChanged = true;
              }
            }
          } else if (ws.dirErrors.get(dirPath) !== msg) {
            ws.dirErrors.set(dirPath, msg);
            treeChanged = true;
            if (ws.dirPath === dirPath) activeDirGalleryChanged = true;
          }
        }
      }
      ws.hydratedTree = true;
    }

    if (treeChanged) {
      renderWorkspaceTreeIfVisible(podId);
    }
    if (activeDirGalleryChanged && ws.dirPath && !ws.filePath) {
      renderWorkspaceViewerIfVisible(podId, { preserveScroll: true });
    }

    const openPath = ws.filePath;
    if (openPath && !ws.fileLoading) {
      await refreshOpenWorkspacePreview(pod, ws, openPath, wildcard, changedPaths);
    }
  } finally {
    ws.autoRefreshing = false;
    if ((ws.autoRefreshWildcard || ws.autoRefreshPaths.size > 0) && !ws.autoRefreshTimer && isWorkspaceFilesVisibleForPod(podId)) {
      ws.autoRefreshTimer = setTimeout(() => {
        ws.autoRefreshTimer = 0;
        void flushWorkspaceAutoRefresh(podId);
      }, WORKSPACE_AUTOREFRESH_DEBOUNCE_MS);
    }
  }
}

function scheduleWorkspaceAutoRefresh(podId, paths) {
  if (!podId || isDemoMode()) return;
  const pod = state.pods.find((p) => p.id === podId);
  if (!pod || isPodLocked(pod)) return;
  const ws = getWsState(podId);
  if (ws.locked) return;

  const cleanPaths = [];
  if (Array.isArray(paths)) {
    for (const raw of paths) {
      const s = String(raw || "").trim();
      if (!s) continue;
      cleanPaths.push(normalizeWorkspaceDirPath(s));
    }
  }
  if (cleanPaths.length === 0) {
    ws.autoRefreshWildcard = true;
  } else {
    for (const p of cleanPaths) ws.autoRefreshPaths.add(p);
  }

  if (!ws.hydratedTree && !ws.hydratingTree && !ws.filePath && !ws.dirPath) {
    ws.autoRefreshWildcard = false;
    ws.autoRefreshPaths.clear();
    return;
  }

  if (!isWorkspaceFilesVisibleForPod(podId)) {
    return;
  }

  if (ws.autoRefreshTimer) clearTimeout(ws.autoRefreshTimer);
  ws.autoRefreshTimer = setTimeout(() => {
    ws.autoRefreshTimer = 0;
    void flushWorkspaceAutoRefresh(podId);
  }, WORKSPACE_AUTOREFRESH_DEBOUNCE_MS);
}

function handleWorkspaceChangedEvent(ev) {
  if (!ev || isDemoMode()) return;
  if (ssePodLocked(ev)) return;
  const p = ev.payload || {};
  const podId = ev.pod_id || p.pod_id;
  if (!podId) return;
  const paths = Array.isArray(p.paths) ? p.paths : [];
  scheduleWorkspaceAutoRefresh(podId, paths);
}

function handleShowFileEvent(ev) {
  const p = ev.payload || {};
  const podId = ev.pod_id || p.pod_id;
  const botId = ev.bot_id || p.bot_id;
  const path = p.path || "";
  if (!podId || !path) return;
  const startLine = p.start_line || p.line || 0;
  const endLine = p.end_line || startLine || 0;
  const anchor = normalizeAnchorInput(p.anchor || "");
  const selPod = selectedPod();
  const isSelected = botId === state.selectedBotId || (!botId && selPod && selPod.id === podId);
  if (isSelected) {
    openWorkspaceTarget(podId, path, {
      startLine,
      endLine,
      anchor,
      isDir: Boolean(p.is_dir),
      reveal: true,
    });
  } else {
    // Store for this Pod without hijacking the currently-viewed Pod.
    const ws = getWsState(podId);
    ws.showTreeInCompactViewer = false;
    ws.pendingTarget = {
      path,
      startLine,
      endLine,
      anchor,
      isDir: Boolean(p.is_dir),
    };
    if (isNarrowWorkspace() && state.mobileActivePane === "chat") {
      state.unreadShownFile = true;
      if (selectedBot()) updateThreadHead(selectedBot());
    }
  }
}

// ---------------------------------------------------------------------------
// Workspace drag-out (paths into chat) + drag-in (external files into the tree)
// ---------------------------------------------------------------------------

function hasWsPathDrag(e) {
  return Boolean(activeWsPathDrag) || Boolean(e.dataTransfer && Array.from(e.dataTransfer.types || []).includes(WS_DRAG_MIME));
}

function readWsPathDrag(e) {
  try {
    if (e.dataTransfer) {
      const raw = e.dataTransfer.getData(WS_DRAG_MIME);
      if (raw) return JSON.parse(raw);
    }
  } catch {
    /* malformed payload: fall through */
  }
  return activeWsPathDrag;
}

function hasExternalFileDrag(e) {
  return !hasWsPathDrag(e) && Boolean(e.dataTransfer && Array.from(e.dataTransfer.types || []).includes("Files"));
}

function resolveWorkspaceUploadTargetDir(e, ws) {
  const t = e.target;
  if (t && typeof t.closest === "function") {
    const dirEl = t.closest(".ws-tree-dir[data-path]");
    if (dirEl && dirEl.dataset.path) return dirEl.dataset.path;
    const fileEl = t.closest(".ws-tree-file[data-path]");
    if (fileEl && fileEl.dataset.path) return parentDir(fileEl.dataset.path);
    const viewerCol = t.closest(".ws-viewer-col");
    if (viewerCol && ws && ws.filePath) return parentDir(ws.filePath);
    if (viewerCol && ws && ws.dirPath) return ws.dirPath;
  }
  return "/workspace";
}

function clearChatWorkspaceDropHighlight() {
  const mainEl = $("#main");
  if (mainEl) {
    mainEl.classList.remove("ws-ref-drag-over");
    delete mainEl.dataset.wsDropHint;
  }
  const composer = $("#thread-composer-slot .composer");
  if (composer) composer.classList.remove("drag-over");
}

function insertWorkspaceRefIntoComposer(bot, refPath) {
  const ta = $("#composer-input");
  if (!ta) return;
  const token = `\`${refPath}\``;
  const focused = document.activeElement === ta;
  const start = focused ? ta.selectionStart : ta.value.length;
  const end = focused ? ta.selectionEnd : ta.value.length;
  const before = ta.value.slice(0, start);
  const after = ta.value.slice(end);
  let insert = token;
  if (start > 0 && !/\s/.test(before[before.length - 1])) insert = " " + insert;
  if (!after || !/^\s/.test(after)) insert = insert + " ";
  ta.value = before + insert + after;
  const caret = before.length + insert.length;
  ta.focus();
  try {
    ta.setSelectionRange(caret, caret);
  } catch {
    /* ignored */
  }
  autosize(ta);
  state.composerDrafts.set(bot.id, ta.value);
  persistComposerDrafts();
}

function renderWorkspaceUploadStatus(ws) {
  const st = ws && ws.uploadStatus;
  if (!st || !st.active) return "";
  return `<div class="ws-upload-status" id="ws-upload-status">${esc(st.text || "Copying…")}</div>`;
}

// Create / update / remove the slim `#ws-upload-status` strip in the live DOM
// (queried directly so XHR progress updates don't rebuild the whole tree rail).
function syncWorkspaceUploadStatus(podId) {
  const ws = getWsState(podId);
  const host = workspaceFilesHost();
  const rail = host && host.querySelector(".ws-tree-rail");
  let el = $("#ws-upload-status");
  const active = Boolean(ws && ws.uploadStatus && ws.uploadStatus.active);
  if (active) {
    if (!el && rail) {
      const header = rail.querySelector(".ws-tree-header");
      el = document.createElement("div");
      el.className = "ws-upload-status";
      el.id = "ws-upload-status";
      if (header) header.insertAdjacentElement("afterend", el);
      else rail.prepend(el);
    }
    if (el) el.textContent = (ws.uploadStatus.text || "Copying…");
  } else if (el) {
    el.remove();
  }
}

function uploadWorkspaceFileXHR(podId, destPath, file, onProgress) {
  return new Promise((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    xhr.open("POST", `/api/pods/${encodeURIComponent(podId)}/workspace/upload?path=${encodeURIComponent(destPath)}`);
    xhr.withCredentials = true;
    xhr.setRequestHeader("Content-Type", "application/octet-stream");
    xhr.upload.onprogress = (ev) => {
      if (typeof onProgress === "function") {
        const pct = ev.lengthComputable ? Math.round((ev.loaded / Math.max(1, ev.total)) * 100) : -1;
        onProgress(ev.loaded, ev.total, pct);
      }
    };
    xhr.onload = () => {
      if (xhr.status >= 200 && xhr.status < 300) return resolve(xhr);
      let msg = `${xhr.status} ${xhr.statusText}`;
      try {
        const j = JSON.parse(xhr.responseText || "{}");
        if (j && (j.error || j.message)) msg = j.error || j.message;
      } catch {
        /* not json */
      }
      const err = new Error(msg);
      err.status = xhr.status;
      reject(err);
    };
    xhr.onerror = () => reject(new Error("network error"));
    xhr.onabort = () => reject(new Error("upload aborted"));
    xhr.send(file);
  });
}

// Recursively read a drop entry (FileSystemEntry) into flat { file, relPath } items.
function readDroppedFileEntry(entry, prefix, out) {
  return new Promise((resolve) => {
    if (!entry) return resolve();
    if (entry.isFile) {
      entry.file(
        (file) => {
          out.push({ file, relPath: (prefix + entry.name).replace(/^\/+/, "") });
          resolve();
        },
        () => resolve()
      );
    } else if (entry.isDirectory) {
      const reader = entry.createReader();
      const readBatch = () => {
        reader.readEntries(
          (batch) => {
            if (!batch || !batch.length) return resolve();
            let pending = batch.length;
            const done = () => {
              if (--pending <= 0) readBatch();
            };
            for (const child of batch) readDroppedFileEntry(child, prefix + entry.name + "/", out).then(done);
          },
          () => resolve()
        );
      };
      readBatch();
    } else {
      resolve();
    }
  });
}

async function uploadDroppedItemsToWorkspace(pod, targetDir, opts = {}) {
  const ws = getWsState(pod.id);
  const entries = opts.entries || [];
  const rawFiles = opts.rawFiles || [];

  const readItems = [];
  for (const entry of entries) await readDroppedFileEntry(entry, "", readItems);

  // Fallback for browsers without webkitGetAsEntry: use the raw File objects.
  let items = readItems;
  if (items.length === 0 && rawFiles.length) {
    items = rawFiles.map((f) => ({ file: f, relPath: f.webkitRelativePath || f.name }));
  }
  if (!items.length) return;

  // Sanitize relative paths and build the upload queue.
  const queue = [];
  for (const it of items) {
    const raw = String(it.relPath || "").replace(/\\/g, "/");
    const segments = raw.split("/").filter((s) => s && s !== ".");
    if (!segments.length) continue;
    if (segments[0] === ".ratchet") continue;
    if (segments.some((s) => s === "..")) continue;
    const destPath = `${targetDir === "/" ? "" : targetDir.replace(/\/+$/, "")}/${segments.join("/")}`;
    queue.push({ file: it.file, relPath: segments.join("/"), destPath });
  }
  if (!queue.length) return;

  ws.uploadStatus = { active: true, text: "" };
  syncWorkspaceUploadStatus(pod.id);

  let okCount = 0;
  let failCount = 0;
  let firstTopPath = "";
  for (let i = 0; i < queue.length; i++) {
    const item = queue[i];
    if (!firstTopPath) {
      const firstSeg = item.relPath.split("/")[0];
      firstTopPath = firstSeg ? `${targetDir === "/" ? "" : targetDir.replace(/\/+$/, "")}/${firstSeg}` : targetDir;
    }
    const label = item.relPath;
    try {
      await uploadWorkspaceFileXHR(pod.id, item.destPath, item.file, (loaded, total, pct) => {
        ws.uploadStatus = { active: true, text: `Copying ${i + 1}/${queue.length} · ${label}${pct >= 0 ? ` (${pct}%)` : ""}…` };
        syncWorkspaceUploadStatus(pod.id);
      });
      okCount++;
    } catch (err) {
      failCount++;
      ws.uploadStatus = { active: true, text: `Copying ${i + 1}/${queue.length} · ${label} failed` };
      syncWorkspaceUploadStatus(pod.id);
    }
  }

  ws.uploadStatus = null;
  syncWorkspaceUploadStatus(pod.id);

  // Expand the target dir plus any newly uploaded top-level directories.
  const newlyExpanded = [];
  if (targetDir !== "/workspace" && !ws.openDirs.has(targetDir)) {
    ws.openDirs.add(targetDir);
    newlyExpanded.push(targetDir);
  }
  const topDirs = new Set();
  for (const item of queue) {
    const segs = item.relPath.split("/");
    if (segs.length > 1) {
      topDirs.add(`${targetDir === "/" ? "" : targetDir.replace(/\/+$/, "")}/${segs[0]}`);
    }
  }
  for (const d of topDirs) {
    if (!ws.openDirs.has(d)) {
      ws.openDirs.add(d);
      newlyExpanded.push(d);
    }
  }
  if (newlyExpanded.length) persistOpenDirsForPod(pod.id, ws.openDirs);

  ws._revealPath = firstTopPath || targetDir;

  await hydrateWorkspaceTree(pod.id, { force: true });
  for (const d of newlyExpanded) await ensureWorkspaceDir(pod.id, d);
  renderWorkspaceAfterMutation(pod.id);

  // Reload an open preview if it is one of the files we just replaced.
  if (ws.filePath) {
    const destSet = new Set(queue.map((q) => q.destPath));
    if (destSet.has(ws.filePath)) await loadWorkspaceFile(pod.id, ws.filePath);
  }

  if (okCount) toast(`Copied ${okCount} file${okCount === 1 ? "" : "s"} to ${targetDir}`, "ok");
  if (failCount) toast(`${failCount} upload${failCount === 1 ? "" : "s"} failed`, "error");
}

function wireWorkspaceDragDrop() {
  const mainEl = $("#main");

  // Drag-out: any draggable tree row / breadcrumb sets a workspace path payload.
  document.addEventListener("dragstart", (e) => {
    const dragEl = e.target && e.target.closest && e.target.closest("[data-ws-drag-path]");
    if (!dragEl) return;
    const pod = selectedPod();
    const path = dragEl.dataset.wsDragPath;
    const isDir = dragEl.dataset.wsDragKind === "dir";
    const refPath = isDir ? (path === "/workspace" ? "/workspace/" : path.replace(/\/+$/, "") + "/") : path;
    activeWsPathDrag = { path, refPath, isDir, podId: pod ? pod.id : "" };
    dragEl.classList.add("is-dragging");
    if (e.dataTransfer) {
      e.dataTransfer.effectAllowed = "copy";
      e.dataTransfer.setData(WS_DRAG_MIME, JSON.stringify(activeWsPathDrag));
      e.dataTransfer.setData("text/plain", `${refPath}`);
    }
  });

  document.addEventListener("dragend", () => {
    document.querySelectorAll("[data-ws-drag-path].is-dragging").forEach((el) => el.classList.remove("is-dragging"));
    activeWsPathDrag = null;
    clearChatWorkspaceDropHighlight();
  });

  // Drop anywhere in the chat log / composer to insert a `/workspace/...` ref.
  if (mainEl) {
    mainEl.addEventListener("dragover", (e) => {
      if (!hasWsPathDrag(e)) return;
      const bot = selectedBot();
      const pod = selectedPod();
      if (!bot || !pod || isPodLocked(pod)) return;
      e.preventDefault();
      if (e.dataTransfer) e.dataTransfer.dropEffect = "copy";
      mainEl.classList.add("ws-ref-drag-over");
      const composer = $("#thread-composer-slot .composer");
      if (composer) composer.classList.add("drag-over");
      mainEl.dataset.wsDropHint = activeWsPathDrag
        ? `Drop to reference ${activeWsPathDrag.refPath} in prompt`
        : "Drop to reference workspace path in prompt";
    });

    mainEl.addEventListener("dragleave", (e) => {
      if (!e.relatedTarget || !mainEl.contains(e.relatedTarget)) clearChatWorkspaceDropHighlight();
    });

    mainEl.addEventListener("drop", (e) => {
      if (!hasWsPathDrag(e)) return;
      e.preventDefault();
      e.stopPropagation();
      const bot = selectedBot();
      const pod = selectedPod();
      const info = readWsPathDrag(e);
      clearChatWorkspaceDropHighlight();
      activeWsPathDrag = null;
      if (info && info.refPath && bot && pod && !isPodLocked(pod)) {
        insertWorkspaceRefIntoComposer(bot, info.refPath);
      }
    });
  }

  // Drag-in: external OS files/folders dropped onto the File Browser get copied
  // into the targeted /workspace directory.
  const pane = $("#workspace-pane");
  if (pane) {
    pane.addEventListener("dragover", (e) => {
      if (!isWorkspaceFilesVisible()) return;
      const pod = selectedPod();
      if (!pod || isPodLocked(pod)) return;
      if (!hasExternalFileDrag(e)) return;
      const filesHost = workspaceFilesHost();
      if (!filesHost || !filesHost.contains(e.target)) return;
      e.preventDefault();
      e.stopPropagation();
      if (e.dataTransfer) e.dataTransfer.dropEffect = "copy";
      const ws = getWsState(pod.id);
      const targetDir = resolveWorkspaceUploadTargetDir(e, ws);
      filesHost.classList.add("ws-upload-drag-over");
      filesHost.dataset.uploadTarget = `Drop to copy into ${targetDir}`;
      filesHost.querySelectorAll(".ws-tree-dir.ws-drop-target").forEach((el) => el.classList.remove("ws-drop-target"));
      const row = [...filesHost.querySelectorAll(".ws-tree-dir")].find((el) => el.dataset.path === targetDir);
      if (row) row.classList.add("ws-drop-target");
    });

    pane.addEventListener("dragleave", (e) => {
      const filesHost = workspaceFilesHost();
      if (!filesHost) return;
      if (!e.relatedTarget || !filesHost.contains(e.relatedTarget)) {
        filesHost.classList.remove("ws-upload-drag-over");
        delete filesHost.dataset.uploadTarget;
        filesHost.querySelectorAll(".ws-tree-dir.ws-drop-target").forEach((el) => el.classList.remove("ws-drop-target"));
      }
    });

    pane.addEventListener("drop", (e) => {
      if (!isWorkspaceFilesVisible()) return;
      const pod = selectedPod();
      if (!pod || isPodLocked(pod)) return;
      if (!hasExternalFileDrag(e)) return;
      const filesHost = workspaceFilesHost();
      if (!filesHost || !filesHost.contains(e.target)) return;
      e.preventDefault();
      e.stopPropagation();
      const ws = getWsState(pod.id);
      const targetDir = resolveWorkspaceUploadTargetDir(e, ws);
      filesHost.classList.remove("ws-upload-drag-over");
      delete filesHost.dataset.uploadTarget;
      filesHost.querySelectorAll(".ws-tree-dir.ws-drop-target").forEach((el) => el.classList.remove("ws-drop-target"));
      // Snapshot BOTH the DataTransfer files and entries synchronously, before
      // the first await, or the browser will reclaim them.
      const rawFiles = [...(e.dataTransfer.files || [])];
      const entries = [...(e.dataTransfer.items || [])]
        .filter((it) => it.kind === "file")
        .map((it) => (typeof it.webkitGetAsEntry === "function" ? it.webkitGetAsEntry() : null))
        .filter(Boolean);
      void uploadDroppedItemsToWorkspace(pod, targetDir, { entries, rawFiles });
    });
  }
}

// ---------------------------------------------------------------------------
// Sidebar drag-and-drop reorder (Pods up/down, Bots within their Pod up/down)
// ---------------------------------------------------------------------------

function clearSidebarReorderHighlights() {
  document.querySelectorAll("#sidebar-pods-slot .is-dragging, #sidebar-pods-slot .drop-before, #sidebar-pods-slot .drop-after").forEach((el) => {
    el.classList.remove("is-dragging", "drop-before", "drop-after");
  });
}

// Clears only the transient before/after insertion lines while the drag is
// still in flight, leaving the dragged row's `is-dragging` ghost untouched.
function clearSidebarDropIndicators() {
  document.querySelectorAll("#sidebar-pods-slot .drop-before, #sidebar-pods-slot .drop-after").forEach((el) => {
    el.classList.remove("drop-before", "drop-after");
  });
}

function reorderIds(currentIds, dragId, beforeId, afterId) {
  const next = currentIds.filter((id) => id !== dragId);
  let insertAt = next.length;
  if (beforeId && next.includes(beforeId)) {
    insertAt = next.indexOf(beforeId);
  } else if (afterId && next.includes(afterId)) {
    insertAt = next.indexOf(afterId) + 1;
  }
  next.splice(insertAt, 0, dragId);
  return next;
}

function arraysEqual(a, b) {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) if (a[i] !== b[i]) return false;
  return true;
}

// Resolves the pod drop target under the cursor: the pod section plus whether
// the pointer sits in the top (before) or bottom (after) half of that pod's
// header row. Returns null for the dragged pod itself (or anything without a
// header), so a self-drop never shows or commits a misleading indicator.
function podDropTarget(e, dragPodId) {
  const section = e.target && e.target.closest ? e.target.closest(".pod-section") : null;
  if (!section) return null;
  const row = section.querySelector(".pod-row[data-pod-drag-id]");
  if (!row) return null;
  const targetId = row.dataset.podDragId;
  if (!targetId || targetId === dragPodId) return null;
  const rect = row.getBoundingClientRect();
  const before = e.clientY < rect.top + rect.height / 2;
  return { section, before, targetId };
}

function wireSidebarReorder() {
  const slot = document.getElementById("sidebar-pods-slot");
  if (!slot) return;

  // Clicking + / ⚙ / 🔒 / TTS speaker must never start an accidental row drag.
  document.addEventListener("pointerdown", (e) => {
    lastPointerDownInIconBtn = Boolean(e.target && e.target.closest && e.target.closest("button, .icon-btn"));
  }, true);

  slot.addEventListener("dragstart", (e) => {
    const botRow = e.target && e.target.closest ? e.target.closest(".bot-row[data-bot-drag-id]") : null;
    const podRow = e.target && e.target.closest ? e.target.closest(".pod-row[data-pod-drag-id]") : null;
    if (lastPointerDownInIconBtn) {
      e.preventDefault();
      return;
    }
    if (botRow) {
      const botId = botRow.dataset.botDragId;
      const podId = botRow.dataset.botPodId;
      activeSidebarDrag = { kind: "bot", botId, podId };
      botRow.classList.add("is-dragging");
      if (e.dataTransfer) {
        e.dataTransfer.effectAllowed = "move";
        e.dataTransfer.setData(BOT_DRAG_MIME, botId);
      }
    } else if (podRow) {
      const podId = podRow.dataset.podDragId;
      activeSidebarDrag = { kind: "pod", podId };
      podRow.classList.add("is-dragging");
      if (e.dataTransfer) {
        e.dataTransfer.effectAllowed = "move";
        e.dataTransfer.setData(POD_DRAG_MIME, podId);
      }
    } else {
      activeSidebarDrag = null;
    }
  });

  slot.addEventListener("dragover", (e) => {
    if (!activeSidebarDrag) return;
    if (activeSidebarDrag.kind === "pod") {
      const target = podDropTarget(e, activeSidebarDrag.podId);
      if (target) {
        const current = state.pods.map((p) => p.id);
        const next = reorderIds(current, activeSidebarDrag.podId, target.before ? target.targetId : null, target.before ? null : target.targetId);
        if (!arraysEqual(current, next)) {
          e.preventDefault();
          if (e.dataTransfer) e.dataTransfer.dropEffect = "move";
          clearSidebarDropIndicators();
          target.section.classList.add(target.before ? "drop-before" : "drop-after");
          return;
        }
      }
      // Dragged pod itself, an adjacent no-op slot, or no section under the
      // cursor: show no indicator (and no drop affordance) to avoid a line that
      // would not move anything.
      clearSidebarDropIndicators();
      return;
    }
    if (activeSidebarDrag.kind === "bot") {
      const targetRow = e.target && e.target.closest ? e.target.closest(".bot-row[data-bot-drag-id]") : null;
      if (targetRow && targetRow.dataset.botPodId === activeSidebarDrag.podId) {
        const rect = targetRow.getBoundingClientRect();
        const before = e.clientY < rect.top + rect.height / 2;
        e.preventDefault();
        if (e.dataTransfer) e.dataTransfer.dropEffect = "move";
        clearSidebarReorderHighlights();
        targetRow.classList.add(before ? "drop-before" : "drop-after");
      }
    }
  });

  slot.addEventListener("dragleave", (e) => {
    const related = e.relatedTarget;
    // Clear only the insertion line when the cursor leaves the sidebar; the
    // dragged row keeps its ghost until the drag actually ends (drop/dragend).
    if (!related || !slot.contains(related)) clearSidebarDropIndicators();
  });

  slot.addEventListener("drop", async (e) => {
    const drag = activeSidebarDrag;
    if (!drag) return;
    let beforeId = null;
    let afterId = null;
    let targetRow = null;
    if (drag.kind === "pod") {
      const target = podDropTarget(e, drag.podId);
      if (target) {
        if (target.before) beforeId = target.targetId;
        else afterId = target.targetId;
      }
    } else if (drag.kind === "bot") {
      targetRow = e.target && e.target.closest ? e.target.closest(".bot-row[data-bot-drag-id]") : null;
      if (targetRow && targetRow.dataset.botPodId === drag.podId) {
        const rect = targetRow.getBoundingClientRect();
        const before = e.clientY < rect.top + rect.height / 2;
        if (before) beforeId = targetRow.dataset.botDragId;
        else afterId = targetRow.dataset.botDragId;
      }
    }
    clearSidebarReorderHighlights();
    activeSidebarDrag = null;
    if (!beforeId && !afterId) return;

    try {
      if (drag.kind === "pod") {
        const current = state.pods.map((p) => p.id);
        const next = reorderIds(current, drag.podId, beforeId, afterId);
        if (arraysEqual(current, next)) return;
        e.preventDefault();
        const byId = new Map(state.pods.map((p) => [p.id, p]));
        state.pods = next.map((id) => byId.get(id)).filter(Boolean);
        renderSidebar();
        await api("/api/pods/order", { method: "PUT", body: { pod_ids: next } });
      } else {
        const pod = state.pods.find((p) => p.id === drag.podId);
        if (!pod || !Array.isArray(pod.bots)) return;
        const current = pod.bots.map((b) => b.id);
        const next = reorderIds(current, drag.botId, beforeId, afterId);
        if (arraysEqual(current, next)) return;
        e.preventDefault();
        const byId = new Map(pod.bots.map((b) => [b.id, b]));
        pod.bots = next.map((id) => byId.get(id)).filter(Boolean);
        renderSidebar();
        await api(`/api/pods/${encodeURIComponent(drag.podId)}/bots/order`, { method: "PUT", body: { bot_ids: next } });
      }
    } catch (err) {
      toast(err.message, "error");
      await refreshPods();
    }
  });

  slot.addEventListener("dragend", () => {
    activeSidebarDrag = null;
    clearSidebarReorderHighlights();
  });
}

// ---------------------------------------------------------------------------
// 9b. Pod-wide tmux terminal (xterm.js + addon-fit over WebSocket)
// ---------------------------------------------------------------------------

function getTerminalCtrl(podId) {
  return state.terminalsByPod.get(podId) || null;
}

function createTerminalCtrl(podId) {
  return {
    podId,
    ws: null,
    term: null,
    fitAddon: null,
    status: "idle", // idle | checking | connecting | live | detached | off | error | locked
    errorMsg: "",
    mode: "",
    resizeObserver: null,
    pingTimer: 0,
    countdownTimer: 0,
    xtermContainer: null,
    lastSentCols: 0,
    lastSentRows: 0,
  };
}

function stopTerminalCountdown(ctrl) {
  if (ctrl.countdownTimer) {
    clearInterval(ctrl.countdownTimer);
    ctrl.countdownTimer = 0;
  }
}

// Teardown a controller's WebSocket + xterm (never touches the pod's tmux; the
// WS close merely detaches the client — tmux keeps running server-side).
function disposePodTerminal(podId, opts = {}) {
  const ctrl = state.terminalsByPod.get(podId);
  if (!ctrl) return;
  stopTerminalCountdown(ctrl);
  if (ctrl.pingTimer) {
    clearInterval(ctrl.pingTimer);
    ctrl.pingTimer = 0;
  }
  if (ctrl.resizeObserver) {
    try {
      ctrl.resizeObserver.disconnect();
    } catch {
      /* noop */
    }
    ctrl.resizeObserver = null;
  }
  if (ctrl.ws) {
    try {
      ctrl.ws.onopen = ctrl.ws.onmessage = ctrl.ws.onerror = ctrl.ws.onclose = null;
      if (ctrl.ws.readyState === WebSocket.OPEN || ctrl.ws.readyState === WebSocket.CONNECTING) ctrl.ws.close();
    } catch {
      /* noop */
    }
    ctrl.ws = null;
  }
  if (ctrl.term) {
    try {
      ctrl.term.dispose();
    } catch {
      /* noop */
    }
    ctrl.term = null;
    ctrl.fitAddon = null;
  }
  ctrl.xtermContainer = null;
  ctrl.lastSentCols = 0;
  ctrl.lastSentRows = 0;
  ctrl.status = opts.status || "off";
  if (opts.errorMsg !== undefined) ctrl.errorMsg = opts.errorMsg;
}

// Only ONE terminal is mounted in the shared #ws-terminal-host at a time. When
// another Pod's terminal is about to mount, tear the previous Pod's down (its
// tmux keeps running and is re-attached next time that Pod is selected, unless
// the user explicitly detached from it).
function disposeOtherPodTerminals(exceptPodId) {
  for (const [pid, c] of [...state.terminalsByPod.entries()]) {
    if (pid === exceptPodId) continue;
    if (c && c.status === "detached") {
      disposePodTerminal(pid, { status: "detached" });
      continue;
    }
    disposePodTerminal(pid, { status: "off" });
    state.terminalsByPod.delete(pid);
  }
}

function fmtCountdown(iso) {
  if (!iso) return "—";
  const ms = new Date(iso).getTime() - Date.now();
  if (!Number.isFinite(ms) || ms <= 0) return "0s";
  const s = Math.max(0, Math.floor(ms / 1000));
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  const sec = s % 60;
  if (h > 0) return `${h}h ${m}m`;
  if (m > 0) return `${m}m ${sec}s`;
  return `${sec}s`;
}

function updateTerminalCountdownBadge(pod) {
  const badge = document.querySelector("#ws-terminal-host #term-countdown");
  if (!badge) return;
  const until = pod.vm_status && pod.vm_status.unlocked_until;
  badge.textContent = `🔒 Locks in ${fmtCountdown(until)}`;
  const ms = until ? new Date(until).getTime() - Date.now() : NaN;
  const totalMs = podAutoLockWindowMs(pod);
  const warnMs = totalMs > 0 ? totalMs * 0.2 : 15 * 60 * 1000;
  const critMs = totalMs > 0 ? Math.min(2 * 60 * 1000, totalMs * 0.05) : 2 * 60 * 1000;
  badge.classList.toggle("warn", Number.isFinite(ms) && ms > 0 && ms < warnMs);
  badge.classList.toggle("critical", Number.isFinite(ms) && ms > 0 && ms <= critMs);
}

let lastAutoLockWarnSig = "";
let lastAutoLockExpiredRefreshAt = 0;

function syncAutoLockWarnings(opts = {}) {
  const nowMs = Date.now();
  const expiring = computeExpiringUnlockedPods(nowMs);
  const sig = expiring.map((x) => `${x.pod.id}:${x.critical ? "c" : "w"}`).join(",");

  for (const x of expiring) {
    const leaseKey = `${x.pod.id}@${x.untilIso}`;
    if (!state.warnedAutoLockLeases.has(leaseKey)) {
      state.warnedAutoLockLeases.add(leaseKey);
      const podTitle = x.pod.display_name || x.pod.slug || "Pod";
      toast(
        `⚠️ Encrypted Pod "${podTitle}" has ${x.pctLabel} FIDO auth time left (${fmtCountdown(x.untilIso)}) — extend timeout lest it auto-lock.`,
        "warn"
      );
    }
  }

  if (sig !== lastAutoLockWarnSig) {
    lastAutoLockWarnSig = sig;
    if (!opts.skipSidebarRender && !activeSidebarDrag) {
      renderSidebar();
    }
    if (!opts.skipBannerRender) {
      updateThreadBanner(selectedBot(), selectedPod());
    }
  } else {
    for (const x of expiring) {
      const cd = fmtCountdown(x.untilIso);
      const escId = typeof CSS !== "undefined" && CSS.escape ? CSS.escape(x.pod.id) : x.pod.id;
      document.querySelectorAll(`[data-autolock-countdown-pod="${escId}"]`).forEach((el) => {
        if (el.textContent !== cd) el.textContent = cd;
      });
      document.querySelectorAll(`[data-autolock-pct-pod="${escId}"]`).forEach((el) => {
        if (el.textContent !== x.pctLabel) el.textContent = x.pctLabel;
      });
    }
  }

  for (const pod of state.pods || []) {
    if (!pod || !pod.encrypted || isPodLocked(pod)) continue;
    const u = pod.vm_status && pod.vm_status.unlocked_until;
    const ms = u ? new Date(u).getTime() - nowMs : NaN;
    if (Number.isFinite(ms) && ms <= 0 && nowMs - lastAutoLockExpiredRefreshAt > 15000) {
      lastAutoLockExpiredRefreshAt = nowMs;
      void refreshPods();
      break;
    }
  }
}

function startTerminalCountdown(ctrl, pod) {
  stopTerminalCountdown(ctrl);
  if (!pod.encrypted) return;
  updateTerminalCountdownBadge(pod);
  ctrl.countdownTimer = setInterval(() => updateTerminalCountdownBadge(pod), 1000);
}

function terminalToolbarHTML(pod, ctrl) {
  const name = pod.slug || pod.display_name || "pod";
  let left;
  if (pod.encrypted) {
    const reupTitle = "Authenticate with the FIDO2 key that unlocked this Pod to extend timeout (Shift+click for +24h)";
    left = `
      <span class="term-badge lock" id="term-countdown">🔒 Locks in ${fmtCountdown(pod.vm_status && pod.vm_status.unlocked_until)}</span>
      <button type="button" class="btn small ghost term-reup" data-action="term-reup-unlock" data-pod-id="${escAttr(pod.id)}" title="${reupTitle}">↻ Extend timeout</button>`;
  } else {
    left = `<span class="term-badge kept" title="Container will not idle-reap while tmux is running">∞ Kept alive</span>`;
  }
  return `
    <div class="term-toolbar">
      <div class="term-toolbar-left">
        <span class="term-badge live">🟢 tmux · ${esc(name)}</span>
        ${left}
      </div>
      <div class="term-toolbar-right">
        <button type="button" class="btn ghost small" data-action="term-detach" data-pod-id="${escAttr(pod.id)}" title="Detach from this tmux session (keeps running in the background)">⏏ Detach</button>
      </div>
    </div>`;
}

function updateTerminalToolbar(pod, ctrl) {
  const host = $("#workspace-pane");
  if (!host) return;
  const tb = host.querySelector("#ws-terminal-host #term-toolbar");
  if (tb) tb.innerHTML = terminalToolbarHTML(pod, ctrl);
  if (pod.encrypted) updateTerminalCountdownBadge(pod);
}

function renderTerminalLocked(host, pod) {
  host.innerHTML = `
    <div class="ws-locked term-locked">
      <div class="ws-locked-icon">🔒</div>
      <div class="ws-locked-title">Encrypted Workspace Locked</div>
      <button type="button" class="btn primary" data-action="open-unlock-pod" data-pod-id="${escAttr(pod.id)}">🔓 Unlock Pod</button>
    </div>`;
}

function renderTerminalChecking(host, pod) {
  host.innerHTML = `<div class="ws-loading"><span class="spinner"></span> Checking tmux status…</div>`;
}

function renderTerminalOff(host, pod, opts = {}) {
  if (opts.locked) {
    renderTerminalLocked(host, pod);
    return;
  }
  const name = pod.display_name || pod.slug;
  const desc = opts.error
    ? esc(opts.error)
    : pod.encrypted
      ? `Start an interactive Pod-wide <code>tmux</code> session in <code>/workspace</code>. Stays alive until you exit <code>tmux</code> (<code>Ctrl-D</code>), detach and destroy it, or the encrypted Pod reaches its Vault lockout time.`
      : `Start an interactive Pod-wide <code>tmux</code> session in <code>/workspace</code>. While <code>tmux</code> is running, the Pod container stays alive indefinitely until you exit <code>tmux</code> (<code>Ctrl-D</code>) or detach and destroy it.`;
  host.innerHTML = `
    <div class="term-off">
      <div class="term-off-icon">&gt;_</div>
      <div class="term-off-name">${esc(name)}</div>
      <div class="term-off-desc">${desc}</div>
      ${opts.error ? `<div class="term-error">${esc(opts.error)}</div>` : ""}
      <button type="button" class="btn primary term-start-btn" data-action="term-start" data-pod-id="${escAttr(pod.id)}">▶ Start Terminal (tmux)</button>
    </div>`;
}

function renderTerminalDetached(host, pod, ctrl) {
  host.innerHTML = `
    <div class="term-off">
      <div class="term-off-icon">&gt;_</div>
      <div class="term-off-name">${esc(pod.display_name || pod.slug)}</div>
      <div class="term-off-desc">Detached — the <code>tmux</code> session is still running in the background and keeping this container alive.</div>
      <div class="term-off-actions">
        <button type="button" class="btn primary" data-action="term-reattach" data-pod-id="${escAttr(pod.id)}">▶ Reattach</button>
        <button type="button" class="btn danger" data-action="term-destroy-prompt" data-pod-id="${escAttr(pod.id)}">✕ Destroy Session…</button>
      </div>
    </div>`;
}

function renderTerminalActive(host, pod, ctrl) {
  const stage = host.querySelector("#ws-xterm-stage");
  if (!stage || !ctrl.term) {
    host.innerHTML = `
      <div class="term-session">
        <div class="term-toolbar" id="term-toolbar">${terminalToolbarHTML(pod, ctrl)}</div>
        <div class="term-stage"><div id="ws-xterm-stage" class="ws-xterm-stage"></div></div>
      </div>`;
    const s = host.querySelector("#ws-xterm-stage");
    if (ctrl.term && s) {
      ctrl.term.open(s);
      ctrl.xtermContainer = s;
      observeTerminalResize(ctrl);
    }
  } else {
    const tb = host.querySelector("#term-toolbar");
    if (tb) tb.innerHTML = terminalToolbarHTML(pod, ctrl);
  }
  requestAnimationFrame(() => {
    fitTerminalCtrl(ctrl);
    if (ctrl.term) ctrl.term.focus();
    startTerminalCountdown(ctrl, pod);
  });
}

function renderTerminalHost(pod, host) {
  if (!host) {
    const pane = $("#workspace-pane");
    host = pane && pane.querySelector("#ws-terminal-host");
  }
  if (!host) return;
  disposeOtherPodTerminals(pod.id);
  const ctrl = getTerminalCtrl(pod.id);
  if (isPodLocked(pod)) {
    if (ctrl && (ctrl.ws || ctrl.term)) disposePodTerminal(pod.id, { status: "locked" });
    renderTerminalLocked(host, pod);
    return;
  }
  if (ctrl && ctrl.ws && ctrl.term && (ctrl.status === "connecting" || ctrl.status === "live")) {
    renderTerminalActive(host, pod, ctrl);
    return;
  }
  if (ctrl && ctrl.status === "detached") {
    renderTerminalDetached(host, pod, ctrl);
    return;
  }
  if (ctrl && ctrl.status === "checking") {
    renderTerminalChecking(host, pod);
    return;
  }
  if (ctrl && ctrl.status === "error") {
    renderTerminalOff(host, pod, { error: ctrl.errorMsg });
    return;
  }
  if (ctrl && ctrl.status === "off") {
    renderTerminalOff(host, pod, {});
    return;
  }
  void checkTerminalStatus(pod, host);
}

async function checkTerminalStatus(pod, host) {
  let ctrl = getTerminalCtrl(pod.id);
  if (!ctrl) {
    ctrl = createTerminalCtrl(pod.id);
    state.terminalsByPod.set(pod.id, ctrl);
  }
  if (ctrl.status === "checking" || ctrl.status === "connecting" || ctrl.status === "live") return;
  ctrl.status = "checking";
  renderTerminalChecking(host, pod);
  try {
    const res = await api(`/api/pods/${encodeURIComponent(pod.id)}/terminal/status`);
    // The user may have switched Pods while this check was in flight; the shared
    // #ws-terminal-host must only ever render the currently-selected Pod.
    if (!selectedPod() || selectedPod().id !== pod.id) return;
    if (res.locked || isPodLocked(pod)) {
      ctrl.status = "locked";
      renderTerminalLocked(host, pod);
      return;
    }
    if (res.active) {
      connectPodTerminal(pod, "attach");
    } else {
      ctrl.status = "off";
      renderTerminalOff(host, pod, {});
    }
  } catch (e) {
    if (selectedPod() && selectedPod().id !== pod.id) return;
    ctrl.status = "error";
    ctrl.errorMsg = e.message || String(e);
    renderTerminalOff(host, pod, { error: ctrl.errorMsg });
  }
}

function syncTerminalPane(pod) {
  const pane = $("#workspace-pane");
  if (!pane) return;
  ensureWorkspacePaneDOM(pane);
  const host = pane.querySelector("#ws-terminal-host");
  if (!host || host.hidden) return;
  const ctrl = getTerminalCtrl(pod.id);
  if (ctrl && ctrl.ws && ctrl.term && (ctrl.status === "live" || ctrl.status === "connecting")) {
    updateTerminalToolbar(pod, ctrl);
    return;
  }
  renderTerminalHost(pod, host);
}

function sendTerminalResize(ctrl, opts = {}) {
  if (!ctrl || !ctrl.term || !ctrl.ws || ctrl.ws.readyState !== WebSocket.OPEN) return;
  const cols = ctrl.term.cols;
  const rows = ctrl.term.rows;
  if (!(cols > 0 && rows > 0)) return;
  if (!opts.force && ctrl.lastSentCols === cols && ctrl.lastSentRows === rows) return;
  ctrl.lastSentCols = cols;
  ctrl.lastSentRows = rows;
  ctrl.ws.send(JSON.stringify({ type: "resize", cols, rows }));
}

function fitTerminalCtrl(ctrl, opts = {}) {
  if (!ctrl || !ctrl.term || !ctrl.fitAddon) return;
  if (ctrl.xtermContainer && (ctrl.xtermContainer.clientWidth === 0 || ctrl.xtermContainer.clientHeight === 0)) return;
  try {
    ctrl.fitAddon.fit();
  } catch {
    /* noop */
  }
  sendTerminalResize(ctrl, opts);
}

// ---------------------------------------------------------------------------
// 9c. Pod Preview (owner-only proxy into a Pod port, framed from its own origin)
// ---------------------------------------------------------------------------
//
// The page a Pod serves is untrusted, so it never shares an origin with this
// app: each Pod port gets its own hostname under the preview domain, and the
// iframe is sandboxed without allow-top-navigation. The app cannot read the
// frame; all it hears back is the error code the proxy's own error pages post.

const POD_PREVIEW_SANDBOX = "allow-scripts allow-same-origin allow-forms allow-modals allow-popups allow-downloads";
// In proxy and dev auth modes a preview session ends 5 minutes after the app
// last vouched for the owner's login, so vouch well inside that.
const POD_PREVIEW_KEEPALIVE_MS = 2 * 60 * 1000;
const POD_PREVIEW_AUTH_RETRY_MS = 15 * 1000;

// One Pod is previewed at a time; picking a bot in another Pod and opening
// Preview there replaces it.
const podPreview = {
  podId: "",
  port: 0,
  path: "/",
  origin: "", // origin of the page in the frame, to check messages against
  status: "idle", // idle | loading | live | disabled | locked | asleep | unreachable | expired | error
  detail: "",
  seq: 0, // bumped per load so a slow response cannot overwrite a newer one
  info: null, // GET /api/pods/{id}/preview for podId
  keepaliveTimer: null,
  lastAuthRetry: 0,
  bookmarks: null, // null until loaded for podId
  bookmarksOpen: false,
  bookmarksError: "",
};

function podPreviewHost() {
  const pane = $("#workspace-pane");
  return pane ? pane.querySelector("#ws-pod-preview-host") : null;
}

function podPreviewFrame() {
  const host = podPreviewHost();
  return host ? host.querySelector("iframe.pod-preview-frame") : null;
}

// The last port and path the owner asked for, per Pod.
function podPreviewPrefs(podId) {
  try {
    const p = JSON.parse(storageGet("ratchet.podPreview." + podId) || "null");
    if (p && Number.isInteger(p.port) && p.port >= 1 && p.port <= 65535) {
      return { port: p.port, path: normalizePodPreviewPath(p.path) };
    }
  } catch {
    /* not json */
  }
  return { port: 0, path: "/" };
}

function normalizePodPreviewPath(path) {
  let p = String(path || "").trim();
  if (!p) return "/";
  if (!p.startsWith("/")) p = "/" + p;
  return p;
}

function stopPodPreviewKeepalive() {
  if (podPreview.keepaliveTimer) clearInterval(podPreview.keepaliveTimer);
  podPreview.keepaliveTimer = null;
}

function startPodPreviewKeepalive(podId) {
  stopPodPreviewKeepalive();
  podPreview.keepaliveTimer = setInterval(() => {
    if (podPreview.podId !== podId) return;
    api(`/api/pods/${encodeURIComponent(podId)}/preview/keepalive`, { method: "POST", body: {} }).catch(() => {
      /* a failed keepalive shows up as an expired session in the frame */
    });
  }, POD_PREVIEW_KEEPALIVE_MS);
}

// Build the toolbar and the iframe once per Pod. Later updates only touch the
// status overlay, so the framed page is never reloaded by a re-render.
function ensurePodPreviewDOM(host, pod) {
  if (host.dataset.podId === pod.id && host.querySelector("iframe.pod-preview-frame")) return;
  stopPodPreviewKeepalive();
  const prefs = podPreviewPrefs(pod.id);
  Object.assign(podPreview, {
    podId: pod.id,
    port: prefs.port,
    path: prefs.path,
    origin: "",
    status: "idle",
    detail: "",
    info: null,
    lastAuthRetry: 0,
    bookmarks: null,
    bookmarksOpen: false,
    bookmarksError: "",
  });
  podPreview.seq += 1;
  host.dataset.podId = pod.id;
  host.innerHTML = `
    <form class="pod-preview-bar" autocomplete="off">
      <button type="button" class="icon-btn" data-action="pod-preview-toggle-bookmarks" title="Bookmarks" aria-label="Preview bookmarks" aria-haspopup="true">★</button>
      <label class="pod-preview-port" title="Port inside the Pod (on 127.0.0.1)">
        <span>Port</span>
        <input type="number" name="port" min="1" max="65535" step="1" inputmode="numeric" placeholder="3000" value="${prefs.port ? prefs.port : ""}" aria-label="Pod port" />
      </label>
      <input type="text" name="path" class="pod-preview-path" spellcheck="false" placeholder="/" value="${escAttr(prefs.path)}" aria-label="Path" title="Path to open. Links followed inside the page do not update this field." />
      <button type="submit" class="btn small primary" title="Load this port and path">Go</button>
      <button type="button" class="icon-btn" data-action="pod-preview-reload" title="Reload" aria-label="Reload preview">↻</button>
      <button type="button" class="icon-btn" data-action="pod-preview-open-tab" title="Open in a new tab" aria-label="Open preview in a new tab">↗</button>
    </form>
    <div class="pod-preview-body">
      <iframe class="pod-preview-frame" title="Pod preview" sandbox="${POD_PREVIEW_SANDBOX}" referrerpolicy="no-referrer" allow=""></iframe>
      <div class="pod-preview-overlay"></div>
      <div class="pod-preview-bookmarks" hidden></div>
    </div>`;
  // Assigned, not added: the host element outlives each Pod's toolbar.
  host.onsubmit = (e) => {
    e.preventDefault();
    if (e.target.matches("form.pod-preview-bookmark-save")) {
      void savePodPreviewBookmark(e.target);
      return;
    }
    const target = readPodPreviewForm();
    if (target) void loadPodPreview(pod.id, target.port, target.path);
  };
}

// --- Bookmarks: saved port + path pairs, kept on the server per Pod ---------

function renderPodPreviewBookmarks() {
  const host = podPreviewHost();
  const box = host && host.querySelector(".pod-preview-bookmarks");
  if (!box) return;
  box.hidden = !podPreview.bookmarksOpen;
  if (!podPreview.bookmarksOpen) {
    box.innerHTML = "";
    return;
  }
  // Keep what the owner has typed into the name field across re-renders.
  const typed = box.querySelector('input[name="name"]');
  const draft = typed ? typed.value : "";
  let list;
  if (podPreview.bookmarksError) {
    list = `<div class="pod-preview-bookmarks-note">${esc(podPreview.bookmarksError)}</div>`;
  } else if (!podPreview.bookmarks) {
    list = `<div class="pod-preview-bookmarks-note"><span class="spinner"></span> Loading…</div>`;
  } else if (podPreview.bookmarks.length === 0) {
    list = `<div class="pod-preview-bookmarks-note">No bookmarks yet.</div>`;
  } else {
    list = podPreview.bookmarks
      .map(
        (b) => `
        <div class="pod-preview-bookmark">
          <button type="button" class="pod-preview-bookmark-open" data-action="pod-preview-open-bookmark" data-bookmark-id="${escAttr(b.id)}" title="${escAttr(`Port ${b.port} ${b.path}`)}">
            <span class="pod-preview-bookmark-name">${esc(b.name)}</span>
            <span class="pod-preview-bookmark-target">:${esc(b.port)}${esc(b.path)}</span>
          </button>
          <button type="button" class="icon-btn" data-action="pod-preview-delete-bookmark" data-bookmark-id="${escAttr(b.id)}" title="Delete bookmark" aria-label="${escAttr(`Delete bookmark ${b.name}`)}">×</button>
        </div>`,
      )
      .join("");
  }
  box.innerHTML = `
    <div class="pod-preview-bookmarks-list">${list}</div>
    <form class="pod-preview-bookmark-save" autocomplete="off">
      <input type="text" name="name" maxlength="100" placeholder="Name for the current port and path" aria-label="Bookmark name" value="${escAttr(draft)}" />
      <button type="submit" class="btn small">Save</button>
    </form>`;
}

async function loadPodPreviewBookmarks() {
  const podId = podPreview.podId;
  const seq = podPreview.seq;
  try {
    const res = await api(`/api/pods/${encodeURIComponent(podId)}/preview/bookmarks`);
    if (podPreview.podId !== podId || podPreview.seq !== seq || podPreview.status === "locked") return;
    podPreview.bookmarks = (res && res.bookmarks) || [];
    podPreview.bookmarksError = "";
  } catch (err) {
    if (podPreview.podId !== podId || podPreview.seq !== seq || podPreview.status === "locked") return;
    podPreview.bookmarks = null;
    podPreview.bookmarksError = err && err.status === 423 ? "Unlock this Pod to see its bookmarks." : `Could not load bookmarks: ${(err && err.message) || err}`;
  }
  renderPodPreviewBookmarks();
}

function togglePodPreviewBookmarks(open) {
  if (!podPreview.podId) return;
  const pod = state.pods.find((p) => p.id === podPreview.podId);
  if ((pod && isPodLocked(pod)) || podPreview.status === "locked" || podPreview.status === "disabled") {
    if (podPreview.bookmarksOpen) {
      podPreview.bookmarksOpen = false;
      renderPodPreviewBookmarks();
    }
    return;
  }
  podPreview.bookmarksOpen = open === undefined ? !podPreview.bookmarksOpen : Boolean(open);
  renderPodPreviewBookmarks();
  // Reload each time it opens: bookmarks can change in another tab, and a
  // Pod that was locked may have been unlocked since.
  if (podPreview.bookmarksOpen) void loadPodPreviewBookmarks();
}

function openPodPreviewBookmark(id) {
  const b = (podPreview.bookmarks || []).find((x) => x.id === id);
  const host = podPreviewHost();
  const form = host && host.querySelector("form.pod-preview-bar");
  if (!b || !form) return;
  form.elements.port.value = String(b.port);
  form.elements.path.value = b.path;
  togglePodPreviewBookmarks(false);
  void loadPodPreview(podPreview.podId, b.port, normalizePodPreviewPath(b.path));
}

async function savePodPreviewBookmark(form) {
  const podId = podPreview.podId;
  const target = readPodPreviewForm();
  if (!podId || !target) return;
  const name = form.elements.name.value.trim();
  if (!name) {
    form.elements.name.focus();
    return;
  }
  try {
    await api(`/api/pods/${encodeURIComponent(podId)}/preview/bookmarks`, {
      method: "POST",
      body: { name, port: target.port, path: target.path },
    });
    form.elements.name.value = "";
  } catch (err) {
    toast(err && err.status === 423 ? "Unlock this Pod to save bookmarks" : `Could not save bookmark: ${(err && err.message) || err}`, "error");
    return;
  }
  if (podPreview.podId === podId) await loadPodPreviewBookmarks();
}

async function deletePodPreviewBookmark(id) {
  const podId = podPreview.podId;
  if (!podId || !id) return;
  try {
    await api(`/api/pods/${encodeURIComponent(podId)}/preview/bookmarks/${encodeURIComponent(id)}`, { method: "DELETE" });
  } catch (err) {
    if (!err || err.status !== 404) {
      toast(`Could not delete bookmark: ${(err && err.message) || err}`, "error");
      return;
    }
  }
  if (podPreview.podId === podId) await loadPodPreviewBookmarks();
}

// Read and validate the toolbar. Returns null (after a toast) on a bad port.
function readPodPreviewForm() {
  const host = podPreviewHost();
  const form = host && host.querySelector("form.pod-preview-bar");
  if (!form) return null;
  const port = Number(form.elements.port.value);
  if (!Number.isInteger(port) || port < 1 || port > 65535) {
    toast("Enter a port between 1 and 65535", "error");
    form.elements.port.focus();
    return null;
  }
  const path = normalizePodPreviewPath(form.elements.path.value);
  form.elements.path.value = path;
  return { port, path };
}

// Tear down any loaded preview iframe, keepalive timer, and cached plaintext
// bookmarks for a Pod that has locked — even while #ws-pod-preview-host is
// hidden behind Files, Terminal, Split, or Chat.
function teardownPodPreviewForLock(podId) {
  if (!podId || podPreview.podId !== podId) return;
  podPreview.seq += 1;
  stopPodPreviewKeepalive();
  podPreview.origin = "";
  podPreview.bookmarks = null;
  podPreview.bookmarksOpen = false;
  podPreview.bookmarksError = "";
  renderPodPreviewBookmarks();
  const frame = podPreviewFrame();
  if (frame && frame.getAttribute("src") !== "about:blank") {
    frame.src = "about:blank";
  }
  if (podPreview.status !== "locked") {
    podPreview.status = "locked";
    podPreview.detail = "";
  }
  renderPodPreviewOverlay();
}

function setPodPreviewStatus(status, detail = "") {
  if (status === "locked") {
    podPreview.status = "locked";
    podPreview.detail = detail;
    if (podPreview.podId) {
      teardownPodPreviewForLock(podPreview.podId);
      podPreview.detail = detail;
    }
    renderPodPreviewOverlay();
    return;
  }
  podPreview.status = status;
  podPreview.detail = detail;
  if (status !== "live" && podPreview.bookmarksOpen) {
    podPreview.bookmarksOpen = false;
    renderPodPreviewBookmarks();
  }
  renderPodPreviewOverlay();
}

function renderPodPreviewOverlay() {
  const host = podPreviewHost();
  const bodyEl = host && host.querySelector(".pod-preview-body");
  if (bodyEl) bodyEl.dataset.status = podPreview.status;
  const overlay = host && host.querySelector(".pod-preview-overlay");
  if (!overlay) return;
  const podId = escAttr(podPreview.podId);
  const retry = `<button type="button" class="btn small" data-action="pod-preview-reload">Try again</button>`;
  const box = (icon, title, body, actions = "") => `
    <div class="ws-locked">
      <div class="ws-locked-icon">${icon}</div>
      <div class="ws-locked-title">${title}</div>
      ${body ? `<div class="pod-preview-note">${body}</div>` : ""}
      ${actions ? `<div class="pod-preview-actions">${actions}</div>` : ""}
    </div>`;
  let html = "";
  switch (podPreview.status) {
    case "live":
      break;
    case "loading":
      html = `<div class="ws-loading"><span class="spinner"></span> Opening port ${esc(podPreview.port)}…</div>`;
      break;
    case "disabled":
      html = box("🌐", "Preview is not set up", "This Ratchet server has no preview domain configured.");
      break;
    case "locked":
      html = box("🔒", "Encrypted Workspace Locked", "Unlock this Pod to preview it.",
        `<button type="button" class="btn primary" data-action="open-unlock-pod" data-pod-id="${podId}">🔓 Unlock Pod</button>`);
      break;
    case "asleep":
      html = box("💤", "The Pod is asleep", "Its container is not running, so nothing is listening. Start it from the Terminal, start your server, then try again.",
        `<button type="button" class="btn small primary" data-action="set-workspace-view" data-view="terminal">&gt;_ Open Terminal</button>${retry}`);
      break;
    case "unreachable": {
      const origin = podPreview.origin;
      const domain = podPreview.info && podPreview.info.domain ? podPreview.info.domain : "";
      html = box("⚠️", "Cannot reach the preview address",
        `The browser could not connect to <code>${esc(origin)}</code>. Check that <code>*.${esc(domain)}</code> resolves to this server and that its certificate covers that name. With a self-signed certificate, open the address in a new tab, accept the certificate, then try again.`,
        `<a class="btn small" href="${escAttr(origin)}/__ratchet_preview/ping" target="_blank" rel="noopener noreferrer">Open address ↗</a>${retry}`);
      break;
    }
    case "expired":
      html = box("⏳", "Preview session ended", "The preview could not confirm your Ratchet login.", retry);
      break;
    case "error":
      html = box("⚠️", "Preview failed", esc(podPreview.detail || "Something went wrong."), retry);
      break;
    default:
      html = box("🌐", "Preview a port in this Pod",
        "Start an HTTP server inside the Pod on 127.0.0.1, enter its port above and press Go. Only you can open it, and only while you are signed in to Ratchet.");
  }
  overlay.innerHTML = html;
  overlay.hidden = html === "";
}

// Point the iframe at a Pod port. Every load gets a fresh single-use ticket:
// the frame opens the ticket URL, the preview origin swaps it for its own
// cookie and redirects to the path.
async function loadPodPreview(podId, port, path) {
  const host = podPreviewHost();
  if (!host || host.dataset.podId !== podId || podPreview.podId !== podId) return;
  const seq = (podPreview.seq += 1);
  const stale = () => seq !== podPreview.seq || podPreview.podId !== podId;
  podPreview.port = port;
  podPreview.path = path;
  storageSet("ratchet.podPreview." + podId, JSON.stringify({ port, path }));
  const pod = state.pods.find((p) => p.id === podId);
  if (pod && isPodLocked(pod)) {
    setPodPreviewStatus("locked");
    return;
  }
  setPodPreviewStatus("loading");
  const base = `/api/pods/${encodeURIComponent(podId)}/preview`;
  try {
    if (!podPreview.info) {
      const info = await api(base);
      if (stale()) return;
      podPreview.info = info;
    }
    if (!podPreview.info || !podPreview.info.enabled) {
      setPodPreviewStatus("disabled");
      return;
    }
    // A frame that cannot connect (DNS, untrusted certificate) fails silently,
    // so find out first. Any HTTP answer at all counts as reachable.
    const origin = String(podPreview.info.origin_template || "").replace("{port}", String(port));
    podPreview.origin = origin;
    try {
      await fetch(origin + "/__ratchet_preview/ping", { mode: "no-cors", credentials: "omit", cache: "no-store" });
    } catch {
      if (!stale()) setPodPreviewStatus("unreachable");
      return;
    }
    if (stale()) return;
    const res = await api(base + "/sessions", { method: "POST", body: { port, path, mode: "iframe" } });
    if (stale()) return;
    const frame = podPreviewFrame();
    if (!frame) return;
    podPreview.origin = res.origin || origin;
    frame.src = res.url;
    startPodPreviewKeepalive(podId);
    setPodPreviewStatus("live");
  } catch (err) {
    if (stale()) return;
    if (err && err.status === 423) setPodPreviewStatus("locked");
    else setPodPreviewStatus("error", (err && err.message) || String(err));
  }
}

// Reload from the toolbar's port and path (the app cannot see where the page
// inside the frame has navigated to).
function reloadPodPreview() {
  if (!podPreview.podId) return;
  const target = readPodPreviewForm();
  if (target) void loadPodPreview(podPreview.podId, target.port, target.path);
}

// Open the same port in a browser tab of its own. A tab is first-party, so it
// gets its own ticket and its own cookie rather than the iframe's.
async function openPodPreviewTab() {
  const podId = podPreview.podId;
  if (!podId) return;
  const target = readPodPreviewForm();
  if (!target) return;
  // Open the tab inside the click, before any await, or it is blocked as a popup.
  const tab = window.open("about:blank", "_blank");
  try {
    const res = await api(`/api/pods/${encodeURIComponent(podId)}/preview/sessions`, {
      method: "POST",
      body: { port: target.port, path: target.path, mode: "tab" },
    });
    if (!tab) {
      toast("The browser blocked the new tab", "error");
      return;
    }
    tab.opener = null; // the Pod page must not get a handle on this app
    tab.location.replace(res.url);
    if (!podPreview.keepaliveTimer) startPodPreviewKeepalive(podId);
  } catch (err) {
    if (tab) tab.close();
    toast(err && err.status === 423 ? "Unlock this Pod to preview it" : `Preview failed: ${(err && err.message) || err}`, "error");
  }
}

function syncPodPreviewPane(pod) {
  const host = podPreviewHost();
  if (!host || host.hidden) return;
  ensurePodPreviewDOM(host, pod);
  if (isPodLocked(pod)) {
    if (podPreview.status !== "locked") {
      setPodPreviewStatus("locked");
    } else {
      teardownPodPreviewForLock(pod.id);
    }
    return;
  }
  if (podPreview.status === "locked") {
    // Just unlocked: pick up where the owner left off.
    if (podPreview.port) void loadPodPreview(pod.id, podPreview.port, podPreview.path);
    else setPodPreviewStatus("idle");
    return;
  }
  const frame = podPreviewFrame();
  const src = frame && frame.getAttribute("src");
  if (podPreview.status === "idle" && podPreview.port && (!src || src === "about:blank")) {
    void loadPodPreview(pod.id, podPreview.port, podPreview.path);
    return;
  }
  renderPodPreviewOverlay();
}

// The proxy's own error pages report their code to the framing app. Accept it
// only from the current frame at the origin this app pointed it at; a page
// served by the Pod has the same origin, so the worst it can do is fake one of
// these states for its own preview.
function onPodPreviewMessage(event) {
  const frame = podPreviewFrame();
  if (!frame || event.source !== frame.contentWindow) return;
  if (!podPreview.origin || event.origin !== podPreview.origin) return;
  const data = event.data;
  if (!data || typeof data !== "object" || data.source !== "ratchet-preview") return;
  switch (data.code) {
    case "auth_required": {
      // The preview cookie is gone or expired: get a new ticket, once.
      const now = Date.now();
      if (podPreview.port && now - podPreview.lastAuthRetry > POD_PREVIEW_AUTH_RETRY_MS) {
        podPreview.lastAuthRetry = now;
        void loadPodPreview(podPreview.podId, podPreview.port, podPreview.path);
      } else {
        setPodPreviewStatus("expired");
      }
      break;
    }
    case "pod_locked":
      setPodPreviewStatus("locked");
      break;
    case "pod_asleep":
      setPodPreviewStatus("asleep");
      break;
    default:
      // Everything else (nothing listening, upstream errors) is explained by
      // the page in the frame, which also retries by itself.
      break;
  }
}

if (typeof window !== "undefined") window.addEventListener("message", onPodPreviewMessage);

function observeTerminalResize(ctrl) {
  if (!ctrl.xtermContainer) return;
  if (ctrl.resizeObserver) ctrl.resizeObserver.disconnect();
  ctrl.resizeObserver = new ResizeObserver(() => {
    requestAnimationFrame(() => {
      fitTerminalCtrl(ctrl);
    });
  });
  ctrl.resizeObserver.observe(ctrl.xtermContainer);
}

function fitActiveTerminal() {
  const pod = selectedPod();
  if (!pod) return;
  const ctrl = getTerminalCtrl(pod.id);
  fitTerminalCtrl(ctrl);
}

function focusActiveTerminal() {
  const pod = selectedPod();
  if (!pod) return;
  const ctrl = getTerminalCtrl(pod.id);
  if (!ctrl || !ctrl.term) return;
  requestAnimationFrame(() => {
    fitTerminalCtrl(ctrl);
    if (ctrl.term) ctrl.term.focus();
  });
}

function handleTerminalLockedMessage(pod, ctrl) {
  const wasActive = Boolean(ctrl && ctrl.ws && (ctrl.status === "live" || ctrl.status === "connecting"));
  pod.vm_status = pod.vm_status || {};
  pod.vm_status.tmux_active = false;
  pod.vm_status.state = "locked";
  pod.vm_status.locked = true;
  pod.locked = true;
  disposePodTerminal(pod.id, { status: "locked" });
  teardownPodPreviewForLock(pod.id);
  renderSidebar();
  const pane = $("#workspace-pane");
  const host = pane && pane.querySelector("#ws-terminal-host");
  if (host && !host.hidden) renderTerminalLocked(host, pod);
  if (wasActive) toast("Encrypted Pod reached lockout time and closed terminal", "error");
}

function handleTerminalTextMessage(pod, ctrl, data) {
  let msg;
  try {
    msg = JSON.parse(data);
  } catch {
    return;
  }
  switch (msg.type) {
    case "ready":
      ctrl.status = "live";
      pod.vm_status = pod.vm_status || {};
      pod.vm_status.tmux_active = true;
      if (msg.unlocked_until) pod.vm_status.unlocked_until = msg.unlocked_until;
      renderSidebar();
      updateTerminalToolbar(pod, ctrl);
      requestAnimationFrame(() => {
        fitTerminalCtrl(ctrl, { force: true });
        if (ctrl.term) ctrl.term.focus();
        startTerminalCountdown(ctrl, pod);
      });
      break;
    case "exit":
      pod.vm_status = pod.vm_status || {};
      pod.vm_status.tmux_active = false;
      disposePodTerminal(pod.id, { status: "off" });
      renderSidebar();
      renderTerminalHost(pod, null);
      break;
    case "inactive":
      pod.vm_status = pod.vm_status || {};
      pod.vm_status.tmux_active = false;
      disposePodTerminal(pod.id, { status: "off" });
      renderSidebar();
      renderTerminalHost(pod, null);
      break;
    case "detached":
      pod.vm_status = pod.vm_status || {};
      pod.vm_status.tmux_active = true;
      disposePodTerminal(pod.id, { status: "detached" });
      renderSidebar();
      renderTerminalHost(pod, null);
      break;
    case "locked":
      handleTerminalLockedMessage(pod, ctrl);
      break;
    case "error":
      pod.vm_status = pod.vm_status || {};
      pod.vm_status.tmux_active = false;
      ctrl.errorMsg = msg.message || "Terminal error";
      disposePodTerminal(pod.id, { status: "error", errorMsg: ctrl.errorMsg });
      renderSidebar();
      renderTerminalHost(pod, null);
      toast(ctrl.errorMsg, "error");
      break;
    case "pong":
      if (msg.unlocked_until && pod.vm_status) {
        pod.vm_status.unlocked_until = msg.unlocked_until;
        updateTerminalToolbar(pod, ctrl);
      }
      break;
  }
}

function connectPodTerminal(pod, mode) {
  const pane = $("#workspace-pane");
  if (!pane) return;
  ensureWorkspacePaneDOM(pane);
  const host = pane.querySelector("#ws-terminal-host");
  if (!host) return;
  disposeOtherPodTerminals(pod.id);

  const TerminalCtor = window.Terminal;
  if (!TerminalCtor) {
    const ctrl = getTerminalCtrl(pod.id) || createTerminalCtrl(pod.id);
    state.terminalsByPod.set(pod.id, ctrl);
    ctrl.status = "error";
    ctrl.errorMsg = "xterm.js failed to load";
    renderTerminalOff(host, pod, { error: ctrl.errorMsg });
    return;
  }

  let ctrl = getTerminalCtrl(pod.id);
  if (ctrl && (ctrl.ws || ctrl.term)) disposePodTerminal(pod.id, { status: "connecting" });
  if (!ctrl) {
    ctrl = createTerminalCtrl(pod.id);
    state.terminalsByPod.set(pod.id, ctrl);
  }
  ctrl.status = "connecting";
  ctrl.mode = mode;
  ctrl.errorMsg = "";

  host.innerHTML = `
    <div class="term-session">
      <div class="term-toolbar" id="term-toolbar">${terminalToolbarHTML(pod, ctrl)}</div>
      <div class="term-stage"><div id="ws-xterm-stage" class="ws-xterm-stage"></div></div>
    </div>`;

  let term;
  try {
    term = new TerminalCtor({
      cursorBlink: true,
      fontFamily: '"JetBrains Mono", "Fira Code", "SFMono-Regular", ui-monospace, Menlo, Consolas, monospace',
      fontSize: 13,
      lineHeight: 1.2,
      scrollback: 5000,
      theme: {
        background: "#0b0e14",
        foreground: "#e6edf3",
        cursor: "#4f9cf9",
        selectionBackground: "rgba(79, 156, 249, 0.28)",
        black: "#1c2332",
        red: "#f85149",
        green: "#7ee787",
        yellow: "#e3b341",
        blue: "#4f9cf9",
        magenta: "#b488f9",
        cyan: "#39c5cf",
        white: "#e6edf3",
        brightBlack: "#5d6a7d",
        brightRed: "#ff9c96",
        brightGreen: "#a5f3b4",
        brightYellow: "#f0c86a",
        brightBlue: "#7ab7ff",
        brightMagenta: "#cbb3ff",
        brightCyan: "#7ee7ef",
        brightWhite: "#ffffff",
      },
    });
  } catch (e) {
    ctrl.status = "error";
    ctrl.errorMsg = String((e && e.message) || e);
    renderTerminalOff(host, pod, { error: ctrl.errorMsg });
    return;
  }
  ctrl.term = term;
  const stage = host.querySelector("#ws-xterm-stage");
  term.open(stage);
  ctrl.xtermContainer = stage;

  const FitAddonCtor = window.FitAddon && (window.FitAddon.FitAddon || window.FitAddon);
  if (FitAddonCtor) {
    try {
      const fitAddon = new FitAddonCtor();
      term.loadAddon(fitAddon);
      fitAddon.fit();
      ctrl.fitAddon = fitAddon;
    } catch {
      ctrl.fitAddon = null;
    }
  }
  observeTerminalResize(ctrl);

  const textEncoder = new TextEncoder();
  term.onData((data) => {
    const ws = ctrl.ws;
    if (ws && ws.readyState === WebSocket.OPEN) ws.send(textEncoder.encode(data));
  });
  if (term.onBinary) {
    term.onBinary((data) => {
      const ws = ctrl.ws;
      if (ws && ws.readyState === WebSocket.OPEN) {
        const bytes = new Uint8Array(data.length);
        for (let i = 0; i < data.length; i++) bytes[i] = data.charCodeAt(i) & 0xff;
        ws.send(bytes);
      }
    });
  }

  if (term.onResize) {
    term.onResize(() => {
      sendTerminalResize(ctrl);
    });
  }

  const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
  const cols = term.cols || 80;
  const rows = term.rows || 24;
  ctrl.lastSentCols = cols;
  ctrl.lastSentRows = rows;
  const wsUrl = `${proto}//${window.location.host}/api/pods/${encodeURIComponent(pod.id)}/terminal/ws?mode=${encodeURIComponent(mode)}&cols=${cols}&rows=${rows}`;
  let ws;
  try {
    ws = new WebSocket(wsUrl);
  } catch (e) {
    ctrl.status = "error";
    ctrl.errorMsg = String((e && e.message) || e);
    renderTerminalOff(host, pod, { error: ctrl.errorMsg });
    return;
  }
  ws.binaryType = "arraybuffer";
  ctrl.ws = ws;

  ws.onopen = () => {
    fitTerminalCtrl(ctrl);
    ctrl.pingTimer = setInterval(() => {
      if (ctrl.ws && ctrl.ws.readyState === WebSocket.OPEN) ctrl.ws.send(JSON.stringify({ type: "ping" }));
    }, 25000);
  };
  ws.onmessage = (ev) => {
    if (typeof ev.data === "string") handleTerminalTextMessage(pod, ctrl, ev.data);
    else if (ev.data instanceof ArrayBuffer && ctrl.term) ctrl.term.write(new Uint8Array(ev.data));
  };
  ws.onerror = () => {
    /* surfaced via onclose (or a text "error" message from the server) */
  };
  ws.onclose = () => {
    if (ctrl.ws !== ws) return; // deliberately disposed elsewhere
    if (ctrl.status === "connecting" || ctrl.status === "live") {
      disposePodTerminal(pod.id, { status: "checking" });
      // Check whether the Pod's tmux session is still running (e.g. proxy idle
      // timeout or control-plane restart) vs exited/locked, and auto-reattach
      // if tmux is still alive.
      void (async () => {
        let res = null;
        for (const delayMs of [150, 1200]) {
          await new Promise((r) => setTimeout(r, delayMs));
          try {
            res = await api(`/api/pods/${encodeURIComponent(pod.id)}/terminal/status`);
            break;
          } catch {
            /* server may be mid-restart */
          }
        }
        const curCtrl = getTerminalCtrl(pod.id);
        if (!curCtrl || curCtrl.status !== "checking") return;
        const isSel = Boolean(selectedPod() && selectedPod().id === pod.id);
        if (res && res.locked) {
          handleTerminalLockedMessage(pod, curCtrl);
          return;
        }
        if (res && res.active) {
          pod.vm_status = pod.vm_status || {};
          pod.vm_status.tmux_active = true;
          renderSidebar();
          if (isSel) connectPodTerminal(pod, "attach");
          else curCtrl.status = "detached";
          return;
        }
        pod.vm_status = pod.vm_status || {};
        pod.vm_status.tmux_active = false;
        curCtrl.status = res ? "off" : "error";
        curCtrl.errorMsg = res ? "" : "Terminal connection closed";
        renderSidebar();
        const pane2 = $("#workspace-pane");
        const host2 = pane2 && pane2.querySelector("#ws-terminal-host");
        if (isSel && host2 && !host2.hidden) {
          renderTerminalOff(host2, pod, curCtrl.errorMsg ? { error: curCtrl.errorMsg } : {});
        }
      })();
    }
  };

  if (pod.encrypted) startTerminalCountdown(ctrl, pod);
}

function detachPodTerminal(pod) {
  if (!pod) return;
  pod.vm_status = pod.vm_status || {};
  pod.vm_status.tmux_active = true;
  disposePodTerminal(pod.id, { status: "detached" });
  renderSidebar();
  const sel = selectedPod();
  if (sel && sel.id === pod.id) renderTerminalHost(pod, null);
  toast("Detached from tmux session (still running in background)");
}

function openDestroyPodTerminalModal(pod) {
  if (!pod) return;
  const ctrl = getTerminalCtrl(pod.id);
  if (ctrl && ctrl.ws && (ctrl.status === "live" || ctrl.status === "connecting")) {
    toast("Detach from the tmux session first before destroying it.", "error");
    return;
  }
  const name = pod.display_name || pod.slug || "this Pod";
  const body = `
    <p style="margin:0 0 10px">Kill the running <code>tmux</code> session in <strong>${esc(name)}</strong> and terminate all processes running inside it?</p>
    <p class="muted small" style="margin:0">Any unsaved work or active commands in those terminal panes will stop immediately, and the container will be eligible for idle reaping again.</p>
    <div style="display:flex; gap:8px; justify-content:flex-end; margin-top:16px">
      <button type="button" class="btn ghost" data-action="close-modal">Cancel</button>
      <button type="button" class="btn danger" data-action="term-destroy-confirm" data-pod-id="${escAttr(pod.id)}">✕ Kill tmux Session</button>
    </div>`;
  openModal("Destroy Running tmux Session?", body);
}

async function stopPodTerminal(pod) {
  let ok = true;
  try {
    await api(`/api/pods/${encodeURIComponent(pod.id)}/terminal/stop`, { method: "POST" });
    pod.vm_status = pod.vm_status || {};
    pod.vm_status.tmux_active = false;
  } catch (e) {
    ok = false;
    toast(e.message, "error");
  }
  disposePodTerminal(pod.id, { status: "off" });
  renderSidebar();
  const sel = selectedPod();
  const pane = $("#workspace-pane");
  const host = pane && pane.querySelector("#ws-terminal-host");
  if (host && !host.hidden && sel && sel.id === pod.id) renderTerminalOff(host, pod, {});
  if (ok) toast("tmux session destroyed", "ok");
}

async function reupPodUnlock(pod, hours = 0) {
  const escId = typeof CSS !== "undefined" && CSS.escape ? CSS.escape(pod.id) : pod.id;
  const btns = [
    ...document.querySelectorAll(`[data-extend-pod-btn="${escId}"], .term-reup[data-pod-id="${escId}"]`),
  ];
  if (!(window.PublicKeyCredential && navigator.credentials && navigator.credentials.get)) {
    toast("WebAuthn is unavailable in this browser context (requires HTTPS or localhost).", "error");
    return;
  }
  const savedLabels = btns.map((el) => ({ el, text: el.textContent }));
  for (const el of btns) {
    el.disabled = true;
    if (!el.classList.contains("autolock-warn") && el.dataset.action !== "pod-extend-unlock-24h") {
      el.textContent = "🔑 Touch key…";
    }
  }
  try {
    const begin = await api(`/api/pods/${encodeURIComponent(pod.id)}/unlock/reup/begin`, { method: "POST", body: {} });
    toast("Touch the FIDO2 security key used to unlock this Pod…");
    const cred = await navigator.credentials.get({ publicKey: decodeRequestOptions(begin.public_key) });
    if (!cred) throw new Error("Security key touch was cancelled.");
    const { output } = extractPRFOutput(cred);
    if (!output) {
      throw new Error("Security key did not return WebAuthn PRF key material. Ensure your key supports FIDO2 hmac-secret.");
    }
    const proof = {
      hours,
      method: "webauthn",
      challenge_id: begin.challenge_id,
      credential: serializeAssertion(cred),
      prf_output: output,
    };
    let res = await api(`/api/pods/${encodeURIComponent(pod.id)}/unlock/reup`, { method: "POST", body: proof });
    if (res && res.pin_migration && res.pin_migration.public_key) {
      toast("One-time upgrade: enter your security key PIN one final time to switch to PIN-free touch unlock…");
      const cred2 = await navigator.credentials.get({ publicKey: decodeRequestOptions(res.pin_migration.public_key) });
      if (!cred2) throw new Error("Security key PIN confirmation was cancelled.");
      const prf2 = extractPRFOutput(cred2);
      if (!prf2.output) {
        throw new Error("Security key did not return WebAuthn PRF output during migration.");
      }
      res = await api(`/api/pods/${encodeURIComponent(pod.id)}/unlock/reup`, {
        method: "POST",
        body: {
          hours,
          method: "webauthn",
          challenge_id: res.pin_migration.challenge_id,
          migration_id: res.pin_migration.migration_id,
          credential: serializeAssertion(cred2),
          prf_output: prf2.output,
        },
      });
      toast("Security key upgraded to touch-only unlock (no PIN needed from now on)", "ok");
    }
    if (res && res.unlocked_until) {
      pod.vm_status = pod.vm_status || {};
      pod.vm_status.unlocked_until = res.unlocked_until;
      if (Number(res.auto_lock_seconds) > 0) {
        pod.vm_status.auto_lock_seconds = Number(res.auto_lock_seconds);
      }
    }
    toast(hours ? "FIDO auth timeout extended (+24h)" : "FIDO auth timeout extended", "ok");
    renderSidebar();
    updateThreadBanner(selectedBot(), selectedPod());
    syncAutoLockWarnings({ skipSidebarRender: true, skipBannerRender: true });
    const modalStatus = $(`#modal-root form[data-form="pod"][data-id="${escId}"] #pod-modal-autolock-status`);
    if (modalStatus) {
      modalStatus.textContent = `Auto-locks ${fmtRelativeUntil(pod.vm_status && pod.vm_status.unlocked_until)} or on Ratchet restart.`;
    }
    const ctrl = getTerminalCtrl(pod.id);
    if (ctrl && ctrl.ws && ctrl.term) updateTerminalToolbar(pod, ctrl);
  } catch (e) {
    toast(e.message, "error");
  } finally {
    for (const s of savedLabels) {
      if (s.el && s.el.isConnected) {
        s.el.disabled = false;
        s.el.textContent = s.text;
      }
    }
  }
}

// ---- Draggable split handle ------------------------------------------------
function setupWorkspaceResizer() {
  const resizer = $("#workspace-resizer");
  const pane = $("#workspace-pane");
  if (!resizer || !pane) return;
  let dragging = false;
  resizer.addEventListener("pointerdown", (e) => {
    if (isNarrowWorkspace()) return;
    e.preventDefault();
    try {
      resizer.setPointerCapture(e.pointerId);
    } catch {
      /* noop */
    }
    dragging = true;
    resizer.classList.add("is-dragging");
    document.body.classList.add("ws-resizing");
  });
  resizer.addEventListener("pointermove", (e) => {
    if (!dragging) return;
    const shell = document.querySelector(".shell");
    if (!shell) return;
    const rect = shell.getBoundingClientRect();
    const width = Math.round(rect.right - e.clientX);
    state.workspaceSplitPx = width;
    applyWorkspaceSplit(pane);
    requestAnimationFrame(fitActiveTerminal);
  });
  const endDrag = () => {
    if (!dragging) return;
    dragging = false;
    resizer.classList.remove("is-dragging");
    document.body.classList.remove("ws-resizing");
    if (state.workspaceSplitPx !== null) storageSet("ratchet.workspaceSplitPx", String(state.workspaceSplitPx));
  };
  resizer.addEventListener("pointerup", endDrag);
  resizer.addEventListener("pointercancel", endDrag);
  resizer.addEventListener("dblclick", () => {
    state.workspaceSplitPx = null;
    storageRemove("ratchet.workspaceSplitPx");
    applyWorkspaceSplit(pane);
    fitActiveTerminal();
    toast("Split reset to default width", "ok");
  });
}

function setupWorkspaceInnerResizer() {
  const pane = $("#workspace-pane");
  if (!pane) return;
  let activeHandle = null;
  pane.addEventListener("pointerdown", (e) => {
    const handle = e.target && e.target.closest ? e.target.closest(".ws-split-resizer") : null;
    if (!handle || !isWorkspaceSplitVisible()) return;
    e.preventDefault();
    try {
      handle.setPointerCapture(e.pointerId);
    } catch {
      /* noop */
    }
    activeHandle = handle;
    activeHandle.classList.add("is-dragging");
    const isRow = effectiveSplitOrientation() === "horizontal";
    document.body.classList.add("ws-resizing");
    document.body.classList.toggle("ws-resizing-row", isRow);
  });
  window.addEventListener("pointermove", (e) => {
    if (!activeHandle) return;
    const bodyEl = pane.querySelector("#ws-split-body");
    if (!bodyEl) return;
    const rect = bodyEl.getBoundingClientRect();
    const isVert = pane.classList.contains("split-vertical");
    if (isVert) {
      const availW = Math.max(1, rect.width - WS_SPLIT_RESIZER_PX);
      if (availW <= 1) return;
      const rawPx = e.clientX - rect.left;
      const clampedPx =
        availW >= WS_SPLIT_MIN_FILES_WIDTH_PX + WS_SPLIT_MIN_TERM_WIDTH_PX
          ? Math.min(Math.max(rawPx, WS_SPLIT_MIN_FILES_WIDTH_PX), availW - WS_SPLIT_MIN_TERM_WIDTH_PX)
          : Math.min(Math.max(rawPx, availW * 0.15), availW * 0.85);
      state.workspaceSplitRatio = Math.min(0.85, Math.max(0.15, clampedPx / availW));
    } else {
      const availH = Math.max(1, rect.height - WS_SPLIT_RESIZER_PX);
      if (availH <= 1) return;
      const rawPx = e.clientY - rect.top;
      const clampedPx =
        availH >= WS_SPLIT_MIN_PANE_HEIGHT_PX * 2
          ? Math.min(Math.max(rawPx, WS_SPLIT_MIN_PANE_HEIGHT_PX), availH - WS_SPLIT_MIN_PANE_HEIGHT_PX)
          : Math.min(Math.max(rawPx, availH * 0.15), availH * 0.85);
      state.workspaceSplitRatio = Math.min(0.85, Math.max(0.15, clampedPx / availH));
    }
    applyWorkspaceInnerSplit(pane);
    requestAnimationFrame(fitActiveTerminal);
  });
  const endInnerDrag = () => {
    if (!activeHandle) return;
    activeHandle.classList.remove("is-dragging");
    activeHandle = null;
    document.body.classList.remove("ws-resizing", "ws-resizing-row");
    if (state.workspaceSplitRatio !== null) {
      storageSet("ratchet.workspaceSplitRatio", state.workspaceSplitRatio.toFixed(4));
    }
  };
  window.addEventListener("pointerup", endInnerDrag);
  window.addEventListener("pointercancel", endInnerDrag);
  pane.addEventListener("dblclick", (e) => {
    const handle = e.target && e.target.closest ? e.target.closest(".ws-split-resizer") : null;
    if (!handle) return;
    state.workspaceSplitRatio = null;
    storageRemove("ratchet.workspaceSplitRatio");
    applyWorkspaceInnerSplit(pane);
    fitActiveTerminal();
    toast("Files / Terminal split reset to 50/50", "ok");
  });
}

function setupWorkspaceTreeResizer() {
  const pane = $("#workspace-pane");
  if (!pane) return;
  let activeHandle = null;
  pane.addEventListener("pointerdown", (e) => {
    const handle = e.target && e.target.closest ? e.target.closest(".ws-tree-resizer") : null;
    if (!handle) return;
    const host = workspaceFilesHost();
    if (!host) return;
    e.preventDefault();
    try {
      handle.setPointerCapture(e.pointerId);
    } catch {
      /* noop */
    }
    activeHandle = handle;
    activeHandle.classList.add("is-dragging");
    document.body.classList.add("ws-resizing");
  });
  window.addEventListener("pointermove", (e) => {
    if (!activeHandle) return;
    const host = workspaceFilesHost();
    if (!host) return;
    const rect = host.getBoundingClientRect();
    if (rect.width <= 0) return;
    const rawWidth = Math.round(e.clientX - rect.left);
    const maxTreePx = Math.max(WS_TREE_MIN_PX, Math.floor(rect.width - WS_PREVIEW_MIN_SLIVER_PX - WS_TREE_RESIZER_PX));
    state.workspaceTreePx = Math.min(Math.max(rawWidth, WS_TREE_MIN_PX), maxTreePx);
    applyWorkspaceTreeSplit(host);
  });
  const endTreeDrag = () => {
    if (!activeHandle) return;
    activeHandle.classList.remove("is-dragging");
    activeHandle = null;
    document.body.classList.remove("ws-resizing");
    if (state.workspaceTreePx !== null) storageSet("ratchet.workspaceTreePx", String(state.workspaceTreePx));
  };
  window.addEventListener("pointerup", endTreeDrag);
  window.addEventListener("pointercancel", endTreeDrag);
  pane.addEventListener("dblclick", (e) => {
    const handle = e.target && e.target.closest ? e.target.closest(".ws-tree-resizer") : null;
    if (!handle) return;
    state.workspaceTreePx = null;
    storageRemove("ratchet.workspaceTreePx");
    applyWorkspaceTreeSplit();
    toast("File tree reset to minimum width", "ok");
  });
}

// ---------------------------------------------------------------------------
// 10. SSE live stream + automatic reconnect & disconnected modal
// ---------------------------------------------------------------------------

const SSE_BACKOFF_MS = [2000, 3000, 5000, 8000, 10000];
const SSE_STALE_TIMEOUT_MS = 45000; // server emits `event: ping` every 15s
const SSE_DISCONNECT_GRACE_MS = 1500;

let sseSource = null;
let sseEverConnected = false;
let sseLastActivityAt = 0;
let sseReconnectTimer = 0;
let sseModalGraceTimer = 0;
let sseReconnectAttempt = 0;
let sseDisconnectReason = ""; // "" | "offline" | "auth" | "network"
let sseRestoring = false;
let sseProbeInFlight = false;
let sseWatchdogStarted = false;

function disconnectRootEl() {
  let el = $("#disconnect-root");
  if (!el) {
    el = document.createElement("div");
    el.id = "disconnect-root";
    el.className = "disconnect-root";
    el.setAttribute("role", "dialog");
    el.setAttribute("aria-modal", "true");
    el.setAttribute("aria-labelledby", "disconnect-title");
    el.hidden = true;
    document.body.appendChild(el);
  }
  return el;
}

function isDisconnectModalVisible() {
  const el = $("#disconnect-root");
  return Boolean(el && !el.hidden);
}

function renderDisconnectModal() {
  const root = disconnectRootEl();
  const isAuth = sseDisconnectReason === "auth";
  const isOffline = sseDisconnectReason === "offline" || (typeof navigator !== "undefined" && navigator.onLine === false);
  const title = sseRestoring
    ? "Restoring live state…"
    : isAuth
      ? "Session expired"
      : isOffline
        ? "Offline"
        : "Disconnected from Ratchet";
  const desc = sseRestoring
    ? "Connection restored. Refreshing bots and messages…"
    : isAuth
      ? "Your login session expired while this tab was idle. Sign in again to restore live updates."
      : isOffline
        ? "Your device appears to be offline. Waiting for the network to return so live state can sync."
        : "The live connection to the server was lost, so the messages behind this dialog may be out of date.";
  const statusText = sseRestoring
    ? "Syncing latest messages…"
    : isAuth
      ? "Checking session in background…"
      : sseReconnectAttempt > 0
        ? `Reconnecting automatically (attempt ${sseReconnectAttempt})…`
        : "Reconnecting automatically…";
  const primaryBtn = isAuth
    ? `<button type="button" class="btn primary" data-action="disconnect-reload">Sign in again</button>`
    : `<button type="button" class="btn primary" data-action="disconnect-retry" ${sseRestoring ? "disabled" : ""}>Retry now</button>`;
  const secondaryBtn = isAuth
    ? `<button type="button" class="btn ghost" data-action="disconnect-retry">Check again</button>`
    : `<button type="button" class="btn ghost" data-action="disconnect-reload">Reload page</button>`;

  root.innerHTML = `
    <div class="disconnect-card ${sseRestoring ? "restoring" : ""}">
      <div class="disconnect-head">
        <span class="disconnect-dot" aria-hidden="true"></span>
        <h2 class="disconnect-title" id="disconnect-title">${esc(title)}</h2>
      </div>
      <p class="disconnect-desc">${esc(desc)}</p>
      <div class="disconnect-status">
        <span class="spinner" aria-hidden="true"></span>
        <span>${esc(statusText)}</span>
      </div>
      <div class="disconnect-actions">
        ${primaryBtn}
        ${secondaryBtn}
      </div>
    </div>`;
  root.hidden = false;
}

function hideDisconnectModal() {
  clearTimeout(sseModalGraceTimer);
  sseModalGraceTimer = 0;
  sseRestoring = false;
  const el = $("#disconnect-root");
  if (el) {
    el.hidden = true;
    el.innerHTML = "";
  }
}

function showDisconnectModalSoon(immediate = false) {
  if (immediate || isDisconnectModalVisible()) {
    clearTimeout(sseModalGraceTimer);
    sseModalGraceTimer = 0;
    renderDisconnectModal();
    return;
  }
  if (sseModalGraceTimer) return;
  sseModalGraceTimer = setTimeout(() => {
    sseModalGraceTimer = 0;
    if (state.sse !== "open" || sseRestoring) {
      renderDisconnectModal();
    }
  }, SSE_DISCONNECT_GRACE_MS);
}

function closeSSESource() {
  if (sseSource) {
    try {
      sseSource.close();
    } catch {
      /* ignore */
    }
    sseSource = null;
  }
}

function markSessionExpired() {
  if (sseDisconnectReason === "auth" && isDisconnectModalVisible()) return;
  sseDisconnectReason = "auth";
  closeSSESource();
  state.sse = "closed";
  renderHeader();
  syncLatestPill();
  showDisconnectModalSoon(true);
  scheduleSSEReconnect();
}

function scheduleSSEReconnect(delayOverrideMs) {
  if (sseReconnectTimer) return;
  const idx = Math.min(sseReconnectAttempt, SSE_BACKOFF_MS.length - 1);
  const delay = typeof delayOverrideMs === "number" ? delayOverrideMs : SSE_BACKOFF_MS[idx];
  sseReconnectTimer = setTimeout(() => {
    sseReconnectTimer = 0;
    void attemptSSEReconnect();
  }, delay);
}

async function attemptSSEReconnect(opts = {}) {
  if (sseProbeInFlight) return;
  clearTimeout(sseReconnectTimer);
  sseReconnectTimer = 0;
  if (opts.resetBackoff) sseReconnectAttempt = 0;

  if (typeof navigator !== "undefined" && navigator.onLine === false) {
    sseDisconnectReason = "offline";
    state.sse = "closed";
    renderHeader();
    syncLatestPill();
    showDisconnectModalSoon(true);
    scheduleSSEReconnect(4000);
    return;
  }

  sseProbeInFlight = true;
  sseReconnectAttempt += 1;
  if (isDisconnectModalVisible()) renderDisconnectModal();

  let probeOk = false;
  try {
    const res = await fetch("/api/me", { method: "GET", cache: "no-store" });
    if (res.status === 401) {
      sseDisconnectReason = "auth";
      state.sse = "closed";
      renderHeader();
      syncLatestPill();
      showDisconnectModalSoon(true);
    } else if (res.ok) {
      probeOk = true;
      sseDisconnectReason = "";
    } else {
      sseDisconnectReason = "network";
      showDisconnectModalSoon(true);
    }
  } catch {
    sseDisconnectReason =
      typeof navigator !== "undefined" && navigator.onLine === false ? "offline" : "network";
    showDisconnectModalSoon(true);
  } finally {
    sseProbeInFlight = false;
  }

  if (probeOk) {
    connectSSE();
  } else {
    scheduleSSEReconnect();
  }
}

async function restoreLiveStateAfterReconnect() {
  sseRestoring = true;
  pruneStaleTtsQueue({ dropAllAuto: true });
  if (isDisconnectModalVisible()) renderDisconnectModal();
  try {
    // Drop stale partial stream buffers; loadThread() re-hydrates any active
    // server-side live stream snapshot cleanly.
    state.streams.clear();
    await Promise.allSettled([refreshMeSilent(), syncOnResume(), refreshLogs()]);
    const selPod = selectedPod();
    if (selPod && !isPodLocked(selPod) && !isDemoMode()) {
      scheduleWorkspaceAutoRefresh(selPod.id, []);
    }
    sendPresence();
  } finally {
    sseRestoring = false;
    if (state.sse === "open") {
      hideDisconnectModal();
    } else if (isDisconnectModalVisible()) {
      renderDisconnectModal();
    }
    syncLatestPill();
  }
}

function handleSSEDisconnected(reason, immediateModal = false) {
  closeSSESource();
  if (reason) sseDisconnectReason = reason;
  state.sse = "closed";
  renderHeader();
  syncLatestPill();
  showDisconnectModalSoon(immediateModal);
  scheduleSSEReconnect();
}

function ensureSSEWatchdog() {
  if (sseWatchdogStarted) return;
  sseWatchdogStarted = true;
  setInterval(() => {
    if (document.hidden) return;
    if (state.sse === "open" && sseLastActivityAt > 0 && Date.now() - sseLastActivityAt > SSE_STALE_TIMEOUT_MS) {
      handleSSEDisconnected("network", true);
    }
  }, 15000);
  window.addEventListener("offline", () => {
    handleSSEDisconnected("offline", true);
  });
  window.addEventListener("online", () => {
    if (state.sse !== "open") {
      void attemptSSEReconnect({ resetBackoff: true });
    }
  });
}

// Periodic reconciliation safety net: every 15s, if any bot still appears to be
// thinking with zero SSE activity for >= 15s (a stuck optimistic "thinking"
// after Send, or a missed bot_state: sleeping), re-read ground truth via a
// throttled refreshPods(). It does nothing when all bots are idle or actively
// streaming.
let stateReconcilerStarted = false;
function ensureStateReconciler() {
  if (stateReconcilerStarted) return;
  stateReconcilerStarted = true;
  setInterval(() => {
    if (document.hidden) return;
    if (anyBotStuckThinking()) {
      reconcileBotStates();
    }
  }, 15000);
}

function connectSSE() {
  ensureSSEWatchdog();
  clearTimeout(sseReconnectTimer);
  sseReconnectTimer = 0;
  closeSSESource();

  const es = new EventSource("/api/events");
  sseSource = es;
  const wasDisconnected = sseEverConnected || isDisconnectModalVisible();
  if (!wasDisconnected) {
    state.sse = "connecting";
    renderHeader();
    syncLatestPill();
  }

  const touch = () => {
    sseLastActivityAt = Date.now();
  };

  es.onopen = () => {
    if (es !== sseSource) return;
    touch();
    clearTimeout(sseReconnectTimer);
    sseReconnectTimer = 0;
    clearTimeout(sseModalGraceTimer);
    sseModalGraceTimer = 0;
    const needsRestore = sseEverConnected && (state.sse === "closed" || isDisconnectModalVisible());
    sseEverConnected = true;
    sseReconnectAttempt = 0;
    sseDisconnectReason = "";
    state.sse = "open";
    renderHeader();
    if (needsRestore) {
      void restoreLiveStateAfterReconnect();
    } else {
      hideDisconnectModal();
      syncLatestPill();
    }
  };
  es.onerror = () => {
    if (es !== sseSource) return;
    const permanentlyClosed = es.readyState === EventSource.CLOSED;
    const offline = typeof navigator !== "undefined" && navigator.onLine === false;
    state.sse = "closed";
    renderHeader();
    syncLatestPill();
    if (permanentlyClosed || offline) {
      // Browser EventSource stops retrying on 401/502/503 or non-SSE responses;
      // take over with our own probe + backoff reconnect loop.
      handleSSEDisconnected(offline ? "offline" : "network", true);
    } else {
      showDisconnectModalSoon(false);
      // If browser's native retry hasn't recovered after a short window,
      // switch to our probe + backoff loop so it never stalls silently.
      scheduleSSEReconnect(3000);
    }
  };
  const onData = (data) => {
    if (es !== sseSource) return;
    touch();
    handleSSEEvent(data);
  };
  es.addEventListener("ping", () => {
    if (es === sseSource) touch();
  });
  es.onmessage = (e) => onData(e.data);
  for (const name of ["message_created", "message_updated", "tool_error_resolved", "token_delta", "reasoning_delta", "bot_state", "bot_created", "bot_updated", "bot_deleted", "pod_vm_status", "checkpoint_created", "log_entry", "show_file", "workspace_changed", "tts_speak", "pods_reordered", "bots_reordered"]) {
    es.addEventListener(name, (e) => onData(e.data));
  }
}

function handleSSEEvent(data) {
  let ev;
  try {
    ev = JSON.parse(data);
  } catch {
    return;
  }
  switch (ev && ev.type) {
    case "connected":
      handleSSEConnected(ev);
      break;
    case "message_created":
      handleMessageCreated(ev);
      break;
    case "message_updated":
    case "tool_error_resolved":
      handleMessageUpdated(ev);
      break;
    case "token_delta":
      handleTokenDelta(ev);
      break;
    case "reasoning_delta":
      handleReasoningDelta(ev);
      break;
    case "bot_state":
      handleBotState(ev);
      break;
    case "bot_created":
      handleBotCreated(ev);
      break;
    case "bot_updated":
      handleBotUpdated(ev);
      break;
    case "bot_deleted":
      handleBotDeleted(ev);
      break;
    case "pod_vm_status":
      handlePodVMStatus(ev);
      break;
    case "checkpoint_created":
      handleCheckpointCreated(ev);
      break;
    case "log_entry":
      handleLogEntry(ev);
      break;
    case "show_file":
      handleShowFileEvent(ev);
      break;
    case "workspace_changed":
      handleWorkspaceChangedEvent(ev);
      break;
    case "tts_speak":
      handleTtsSpeakEvent(ev);
      break;
    case "pods_reordered":
      handlePodsReordered(ev);
      break;
    case "bots_reordered":
      handleBotsReordered(ev);
      break;
  }
}

function handleSSEConnected(ev) {
  state.sseClientId = (ev && ev.payload && ev.payload.client_id) || "";
  sendPresence();
}

function handlePodsReordered(ev) {
  const ids = ev && ev.payload && Array.isArray(ev.payload.pod_ids) ? ev.payload.pod_ids : null;
  if (!ids || !ids.length) return;
  const byId = new Map(state.pods.map((p) => [p.id, p]));
  const ordered = ids.map((id) => byId.get(id)).filter(Boolean);
  for (const p of state.pods) if (!ids.includes(p.id)) ordered.push(p);
  state.pods = ordered;
  renderSidebar();
}

function handleBotsReordered(ev) {
  const podId = (ev && (ev.pod_id || (ev.payload && ev.payload.pod_id))) || null;
  const ids = ev && ev.payload && Array.isArray(ev.payload.bot_ids) ? ev.payload.bot_ids : null;
  if (!podId || !ids || !ids.length) return;
  const pod = state.pods.find((p) => p.id === podId);
  if (!pod || isPodLocked(pod) || !Array.isArray(pod.bots)) return;
  const byId = new Map(pod.bots.map((b) => [b.id, b]));
  const ordered = ids.map((id) => byId.get(id)).filter(Boolean);
  for (const b of pod.bots) if (!ids.includes(b.id)) ordered.push(b);
  pod.bots = ordered;
  renderSidebar();
}

function handleTtsSpeakEvent(ev) {
  if (!ev || !ev.bot_id) return;
  if (ssePodLocked(ev)) return;
  const bot = findBot(ev.bot_id);
  if (!bot) return;
  const payload = ev.payload || {};
  // Record every unlocked tts_speak event into the per-bot spoken history,
  // regardless of the bot's tts_enabled toggle (which only gates playback).
  if (String(payload.text || "").trim()) recordLiveSpeechEvent(bot, payload);
  if (!ttsServerEnabled() || !bot.tts_enabled) return;
  enqueueTtsCue(bot, payload);
}

function handleMessageUpdated(ev) {
  const payload = (ev && ev.payload) || {};
  const botId = (ev && ev.bot_id) || payload.bot_id;
  if (!botId || !payload) return;
  if (ssePodLocked(ev)) return;
  const thread = getThread(botId);
  const seq = Number(payload.seq) || 0;
  const toolCallId = String(payload.tool_call_id || "");
  const isResolved =
    payload.tool_error_resolved !== undefined
      ? Boolean(payload.tool_error_resolved)
      : ev && ev.type === "tool_error_resolved"
        ? true
        : undefined;
  const resolution =
    payload.tool_error_resolution !== undefined
      ? String(payload.tool_error_resolution || "")
      : payload.resolution !== undefined
        ? String(payload.resolution || "")
        : undefined;

  let changed = false;
  for (let i = 0; i < thread.messages.length; i++) {
    const m = thread.messages[i];
    const matchSeq = seq > 0 && m.seq === seq;
    const matchToolCall = !matchSeq && toolCallId && m.role === "tool" && m.tool_call_id === toolCallId;
    if (matchSeq || matchToolCall) {
      const next = { ...m, ...payload };
      if (isResolved !== undefined) next.tool_error_resolved = isResolved;
      if (resolution !== undefined) next.tool_error_resolution = resolution;
      thread.messages[i] = next;
      changed = true;
      break;
    }
  }

  if (isResolved) {
    const prefix = "tf:" + botId + ":";
    const suffixByCall = toolCallId ? ":" + toolCallId : "";
    const suffixBySeq = seq > 0 ? ":seq-" + seq : "";
    for (const k of [...state.openToolFailures]) {
      if (!k.startsWith(prefix)) continue;
      if ((suffixByCall && k.endsWith(suffixByCall)) || (suffixBySeq && k.endsWith(suffixBySeq))) {
        state.openToolFailures.delete(k);
      }
    }
  }

  if (changed && state.selectedBotId === botId) {
    updateThreadTimeline(selectedBot(), selectedPod(), { scroll: "keep" });
  }
}

function handleMessageCreated(ev) {
  const botId = ev.bot_id;
  const msg = ev.payload;
  if (!botId || !msg) return;
  if (ssePodLocked(ev)) return;
  const thread = getThread(botId);
  if (!thread.messages.some((m) => m.seq === msg.seq)) thread.messages.push(msg);
  thread.messages.sort((a, b) => a.seq - b.seq);
  touchBotActivity(botId);
  const isFinalAssistant =
    (msg.role === "assistant" || msg.event_type === "assistant_reply") &&
    !(Array.isArray(msg.tool_calls) && msg.tool_calls.length > 0);
  const isErrorNotice = msg.event_type === "error_notice";
  const taskEventPayload = msg.event_type === "task_event" ? parseTaskEventPayload(msg) || {} : null;
  const isTerminalTaskEvent =
    taskEventPayload !== null &&
    (String(taskEventPayload.action || "") === "completed" ||
      String(taskEventPayload.action || "") === "closed");
  if (msg.role === "assistant" || msg.event_type === "assistant_reply" || msg.event_type === "error_notice") {
    const isFinalReply = !(Array.isArray(msg.tool_calls) && msg.tool_calls.length > 0);
    const streamKey = "th-stream-" + botId;
    if (isFinalReply && state.openThoughts.has(streamKey) && msg.seq) {
      state.openThoughts.delete(streamKey);
      state.openThoughts.add("th-" + msg.seq);
      persistOpenThoughts();
    }
    state.streams.delete(botId);
  }
  // A terminal message means the bot is no longer streaming or running a tool:
  // clear any stuck client-side busy state to sleeping so a dropped
  // bot_state: sleeping can never leave a permanent "thinking" spinner. For a
  // terminal task_event, only settle the TASK itself (botId === task_id): the
  // parent receives the same completed/closed event to wake it up and must not
  // be prematurely settled back to sleeping.
  if (isFinalAssistant || isErrorNotice || (isTerminalTaskEvent && taskEventPayload.task_id === botId)) {
    settleBotToSleeping(botId);
  }
  if (msg.event_type === "interview_response") {
    const iid = extractEventAttr(msg.content, "interview_id");
    if (iid) state.interviewDrafts.delete(iid);
  }
  if (msg.event_type === "secret_response") {
    const sid = extractEventAttr(msg.content, "secret_id");
    if (sid) {
      const sd = state.secretDrafts.get(sid);
      if (sd) sd.value = "";
      state.secretDrafts.delete(sid);
    }
  }
  if (msg.event_type === "alert_dismissed") {
    const aid = extractEventAttr(msg.content, "alert_id");
    if (aid) state.dismissingAlerts.delete(aid);
  }

  // Unread notification (Part 1). Background turns (tab hidden or a different
  // bot selected) increment the durable per-bot unread count.
  if (isUnreadEligibleMessage(msg)) {
    const b = findBot(botId);
    if (b && msg.seq > (b.latest_reply_seq || 0)) b.latest_reply_seq = msg.seq;
    const prevLastRead = state.lastReadSeqByBot.get(botId) || 0;
    if (state.selectedBotId === botId && !document.hidden) {
      markBotRead(botId, msg.seq);
    } else if (msg.seq > prevLastRead) {
      const key = botId + ":" + msg.seq;
      if (!state.countedUnreadSeqs.has(key)) {
        rememberCountedUnread(key);
        state.unreadCountByBot.set(botId, (state.unreadCountByBot.get(botId) || 0) + 1);
        persistUnreadCountByBot();
        syncUnreadDocumentTitle();
      }
    }
  }

  if (state.selectedBotId === botId) {
    updateThreadHead(selectedBot());
    updateThreadBanner(selectedBot(), selectedPod());
    const isFinalAssistant =
      (msg.role === "assistant" || msg.event_type === "assistant_reply") &&
      !(Array.isArray(msg.tool_calls) && msg.tool_calls.length > 0);
    const scrollOpt = isFinalAssistant ? { scroll: "assistant", targetMsgSeq: msg.seq } : { scroll: "bottom" };
    updateThreadTimeline(selectedBot(), selectedPod(), scrollOpt);
  }
  renderSidebar();
}

function smartScroll() {
  const el = $("#thread-scroll");
  if (!el) return;
  const streamEl = $("#msg-stream");
  if (streamEl) scrollForStreamingTurn(el, streamEl);
  else if (isNearBottom(el)) el.scrollTop = el.scrollHeight;
  else showLatestPill(true);
}

function handleTokenDelta(ev) {
  const botId = ev.bot_id;
  if (!botId) return;
  if (ssePodLocked(ev)) return;
  touchBotActivity(botId);
  const p = ev.payload || {};
  const delta = p.delta ?? p.content_delta ?? p.content ?? "";
  if (!delta) return;
  const evSeq = Number(p.seq) || 0;
  const streamExisted = state.streams.has(botId);
  const stream = getOrCreateStream(botId);
  if (evSeq && stream.seq && evSeq <= stream.seq) return; // already in hydrated snapshot
  const firstContent = stream.content === "";
  if (!stream.hydrated) stream.pendingDeltas.push({ kind: "content", delta, seq: evSeq });
  stream.content += delta;
  if (evSeq > stream.seq) stream.seq = evSeq;
  applyBotState(botId, "thinking", "", evSeq);
  if (botId === state.selectedBotId) {
    if (!streamExisted || firstContent) {
      updateThreadHead(selectedBot());
      updateThreadTimeline(selectedBot(), selectedPod(), { scroll: "bottom" });
    } else {
      const el = $("#stream-content");
      if (el) {
        reconcileStreamContent(el, stream.content);
        smartScroll();
      } else {
        updateThreadTimeline(selectedBot(), selectedPod(), { scroll: "bottom" });
      }
    }
    scheduleUpdateTurnNav();
  }
}

function handleReasoningDelta(ev) {
  const botId = ev.bot_id;
  if (!botId) return;
  if (ssePodLocked(ev)) return;
  touchBotActivity(botId);
  const p = ev.payload || {};
  const delta = p.delta ?? p.reasoning_delta ?? p.reasoning ?? "";
  if (!delta) return;
  const evSeq = Number(p.seq) || 0;
  const streamExisted = state.streams.has(botId);
  const stream = getOrCreateStream(botId);
  if (evSeq && stream.seq && evSeq <= stream.seq) return;
  const first = stream.reasoning === "";
  if (!stream.hydrated) stream.pendingDeltas.push({ kind: "reasoning", delta, seq: evSeq });
  stream.reasoning += delta;
  if (evSeq > stream.seq) stream.seq = evSeq;
  applyBotState(botId, "thinking", "", evSeq);
  if (botId === state.selectedBotId) {
    if (!streamExisted || first) {
      updateThreadHead(selectedBot());
    }
    const streamEl = $("#msg-stream");
    const placeholderChip = $("#stream-thought-chip");
    if (!streamEl || placeholderChip) {
      updateThreadTimeline(selectedBot(), selectedPod(), { scroll: "bottom" });
      return;
    }
    const el = $("#stream-reasoning");
    if (el) {
      const nearEnd = el.scrollHeight - el.scrollTop - el.clientHeight < 36;
      el.textContent = combinePriorAndLiveThoughts(el.dataset.priorThoughts, stream.reasoning);
      if (nearEnd) el.scrollTop = el.scrollHeight;
    }
    const liveEl = $("#stream-thought-live");
    if (liveEl) {
      liveEl.hidden = false;
      liveEl.textContent = combinePriorAndLiveThoughts(liveEl.dataset.priorThoughts, stream.reasoning);
      liveEl.scrollTop = liveEl.scrollHeight;
    }
    smartScroll();
  }
}

function handleBotState(ev) {
  const botId = ev.bot_id;
  touchBotActivity(botId);
  const p = ev.payload || {};
  applyBotState(botId, p.state, p.current_activity ?? p.activity, p.seq);
  renderSidebar();
  if (state.selectedBotId === botId) {
    updateThreadHead(selectedBot());
    updateThreadBanner(selectedBot(), selectedPod());
    updateThreadTimeline(selectedBot(), selectedPod(), { scroll: "bottom" });
  }
}

function handleBotCreated(ev) {
  const payload = ev.payload || {};
  const botId = ev.bot_id || payload.id;
  const podId = ev.pod_id || payload.pod_id;
  if (!botId || !podId) return;
  const pod = state.pods.find((p) => p.id === podId);
  if (!pod || isPodLocked(pod)) return;
  if (!Array.isArray(pod.bots)) pod.bots = [];
  if (isTaskBot(payload)) {
    const parentId = payload.parent_bot_id;
    const parent = pod.bots.find((b) => b.id === parentId);
    if (parent) {
      if (!Array.isArray(parent.tasks)) parent.tasks = [];
      const i = parent.tasks.findIndex((t) => t.id === botId);
      if (i >= 0) parent.tasks[i] = payload;
      else parent.tasks.push(payload);
      parent.tasks.sort((a, b) => (a.task_seq || 0) - (b.task_seq || 0));
    }
  } else {
    const i = pod.bots.findIndex((b) => b.id === botId);
    if (i >= 0) pod.bots[i] = payload;
    else pod.bots.push(payload);
  }
  renderSidebar();
  if (!state.userMenuOpen) renderHeader();
  refreshOpenPodBotsPane();
}

function handleBotUpdated(ev) {
  const botId = ev.bot_id || (ev.payload && ev.payload.id);
  const payload = ev.payload || {};
  if (!botId) return;
  const bot = findBot(botId);
  if (!bot) return;
  if (isTaskBot(bot)) {
    // Task mutation: only task-identity/lifecycle/live fields change; never
    // overwrite the parent bot's nested roster or the task's frozen context.
    for (const key of ["task_title", "task_title_manual", "task_description", "task_status", "task_closed_at", "task_result", "task_seq", "name", "state", "current_activity", "latest_reply_seq", "active_schedule_count"]) {
      if (payload[key] !== undefined) bot[key] = payload[key];
    }
    const parent = findParentBot(bot.id);
    if (parent && Array.isArray(parent.tasks)) parent.tasks.sort((a, b) => (a.task_seq || 0) - (b.task_seq || 0));
  } else {
    // Real-bot update. Only copy the mutable live/config keys; the payload for a
    // real-bot update omits `tasks`, so the nested task roster is preserved.
    for (const key of ["tts_enabled", "tts_voice", "tts_style", "tts_style_prompt", "avatar_head", "avatar_config", "display_name", "name", "description", "latest_reply_seq", "active_schedule_count", "archived"]) {
      if (payload[key] !== undefined) bot[key] = payload[key];
    }
  }
  renderSidebar();
  if (!state.userMenuOpen) renderHeader();
  const sel = selectedBot();
  if (sel) {
    const pod = findPodForBot(sel.id);
    if (botId === sel.id) {
      updateComposerSettingsMenu();
      updateThreadHead(sel);
      updateThreadBanner(sel, pod);
      updateThreadTimeline(sel, pod, { scroll: "keep" });
    } else if (document.querySelector(`.msg.bot-inbound[data-sender-bot-id="${CSS.escape(botId)}"]`)) {
      updateThreadTimeline(sel, pod, { scroll: "keep" });
    }
  }
  if (bot.archived) {
    const podId = bot.pod_id || (ev.payload && ev.payload.pod_id);
    deselectArchivedOrRemovedBot(botId, podId);
    deselectChildTaskIfParentArchived(botId, podId);
  }
  refreshOpenPodBotsPane();
}

function handleBotDeleted(ev) {
  const botId = ev.bot_id || (ev.payload && ev.payload.id);
  if (!botId) return;
  const pod = findPodForBot(botId);
  const podId = (ev.payload && ev.payload.pod_id) || (pod && pod.id) || "";
  const parentBotId = (ev.payload && ev.payload.parent_bot_id) || "";
  if (pod && Array.isArray(pod.bots)) {
    if (parentBotId) {
      const parent = pod.bots.find((b) => b.id === parentBotId);
      if (parent && Array.isArray(parent.tasks)) parent.tasks = parent.tasks.filter((t) => t.id !== botId);
    } else {
      pod.bots = pod.bots.filter((b) => b.id !== botId);
    }
  }
  state.threads.delete(botId);
  state.lastReadSeqByBot.delete(botId);
  state.speechHistory.delete(botId);
  state.lastInterruptedCaptionByBot.delete(botId);
  if (state.speechHistoryModalBotId === botId) closeModal();
  persistLastReadSeqByBot();
  if (state.composerDrafts.has(botId)) {
    state.composerDrafts.delete(botId);
    persistComposerDrafts();
  }
  // A deleted task (always closed before delete) switches cleanly to its parent.
  deselectArchivedOrRemovedBot(botId, podId, parentBotId || undefined);
  state.lastInterruptedCaptionByBot.delete(botId);
  // If the parent is the thread on screen, re-render its timeline so historical
  // task_event cards for the now-missing task flip to non-clickable "(deleted)".
  if (parentBotId && state.selectedBotId === parentBotId) {
    updateThreadTimeline(selectedBot(), selectedPod(), { scroll: "keep" });
  }
  renderSidebar();
  refreshOpenPodBotsPane();
}

function handlePodVMStatus(ev) {
  const podId = ev.pod_id || (ev.payload && ev.payload.pod_id);
  const p = ev.payload || {};
  if (!podId) return;
  const pod = state.pods.find((x) => x.id === podId);
  if (pod) {
    const prevLocked = isPodLocked(pod);
    const prevTmux = Boolean(pod.vm_status && pod.vm_status.tmux_active);
    pod.vm_status = p;
    if (typeof p.locked === "boolean") pod.locked = p.locked;
    else if (p.state === "locked") pod.locked = true;
    const nowLocked = isPodLocked(pod);
    renderSidebar();

    // Scrub chat state while locked, and drop the chat log + composer if the
    // selected bot lives in this Pod.
    if (nowLocked) {
      purgeLockedPodClientState(podId);
      const lockedSelPod = selectedPod();
      if (lockedSelPod && lockedSelPod.id === podId) {
        state.mountedBotId = null;
        renderMain();
        const ws = state.workspaceByPod.get(podId);
        if (ws) {
          ws.locked = true;
          ws.hydratedTree = false;
        }
        syncWorkspacePane();
        renderHeader();
      }
    }

    const selPod = selectedPod();

    // Forceful close of a live terminal and preview iframe when an encrypted Pod locks.
    if (nowLocked && !prevLocked) {
      teardownPodPreviewForLock(podId);
      const ctrl = getTerminalCtrl(podId);
      const wasActive = Boolean(ctrl && ctrl.ws && (ctrl.status === "live" || ctrl.status === "connecting"));
      if (ctrl && (ctrl.ws || ctrl.term || ctrl.status === "detached")) {
        disposePodTerminal(podId, { status: "locked" });
        const pane = $("#workspace-pane");
        const host = pane && pane.querySelector("#ws-terminal-host");
        if (host && !host.hidden && selPod && selPod.id === podId) renderTerminalLocked(host, pod);
        if (wasActive) toast("Encrypted Pod reached lockout time and closed terminal", "error");
      }
    }

    updateThreadBanner(selectedBot(), selPod);
    syncAutoLockWarnings({ skipSidebarRender: true, skipBannerRender: true });
    if (selPod && selPod.id === podId && selectedBot()) {
      if (nowLocked !== prevLocked) syncWorkspacePane();
      else if (isWorkspaceTerminalVisible()) syncTerminalPane(selPod);
    }

    // If tmux flipped on externally, drop a stale "off" cache so reopening the
    // terminal auto-attaches instead of showing a stale Terminal Off.
    const nowTmux = Boolean(pod.vm_status && pod.vm_status.tmux_active);
    if (nowTmux && !prevTmux) {
      const ctrl = getTerminalCtrl(podId);
      if (ctrl && !ctrl.ws && !ctrl.term && ctrl.status === "off") state.terminalsByPod.delete(podId);
    } else if (!nowTmux && prevTmux) {
      const ctrl = getTerminalCtrl(podId);
      if (ctrl && !ctrl.ws && !ctrl.term && ctrl.status === "detached") {
        ctrl.status = "off";
        if (selPod && selPod.id === podId && isWorkspaceTerminalVisible()) {
          renderTerminalHost(pod, null);
        }
      }
    }
    // Live toolbar countdown / keep-alive for a currently-visible terminal.
    const ctrl2 = getTerminalCtrl(podId);
    if (ctrl2 && ctrl2.ws && ctrl2.term && selPod && selPod.id === podId && isWorkspaceTerminalVisible()) {
      updateTerminalToolbar(pod, ctrl2);
    }
  }
}

function handleCheckpointCreated(ev) {
  const botId = ev.bot_id;
  const cp = ev.payload;
  if (!botId || !cp) return;
  if (ssePodLocked(ev)) return;
  const thread = getThread(botId);
  if (!thread.checkpoints.some((c) => c.id === cp.id)) thread.checkpoints.push(cp);
  if (state.selectedBotId === botId) updateThreadTimeline(selectedBot(), selectedPod(), { scroll: "bottom" });
}

function handleLogEntry(ev) {
  const entry = ev.payload;
  if (!entry) return;
  if (!state.logs.some((l) => l.id === entry.id && l.time === entry.time)) {
    state.logs.unshift(entry);
    if (state.logs.length > 200) state.logs.length = 200;
  }
  const listEl = $("#logs-modal-list");
  if (listEl) {
    markAllErrorLogsRead();
    listEl.innerHTML = renderLogItems();
  } else if (entry.level === "error" || entry.level === "warn") {
    if (entry.level === "error") state.unreadErrors += 1;
    toast(`${entry.source || "error"}: ${entry.message}`, "error");
  }
  renderHeader();
}

// ---------------------------------------------------------------------------
// 11. Event delegation, keyboard & boot
// ---------------------------------------------------------------------------

function switchVisualTab(el) {
  const card = el.closest(".visual-card");
  if (!card) return;
  const tab = el.dataset.visualTab;
  card.querySelectorAll(".visual-tab").forEach((t) => t.classList.toggle("active", t === el));
  card.querySelectorAll(".visual-body").forEach((b) => (b.hidden = b.dataset.body !== tab));
}

function visualSVGString(card) {
  if (card.dataset.svg) return b64decode(card.dataset.svg);
  const svgEl = card.querySelector(".mermaid-render svg");
  if (svgEl) return svgEl.outerHTML;
  return "";
}

function downloadText(filename, text, mime) {
  const blob = new Blob([text], { type: mime || "text/plain" });
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = filename;
  a.click();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

document.addEventListener("click", (e) => {
  if (!e.target.closest(".composer-menu-wrap")) closeComposerMenus();
  if (!e.target.closest(".user-menu-wrap")) closeUserMenu();
  if (!e.target.closest(".pane-dropdown-wrap")) closePaneMenu();
  if (!e.target.closest(".context-menu") && !e.target.closest("[data-action='bot-menu'], [data-action='task-menu']")) closeContextMenu();
  // Markdown heading permalinks, in-document `#section` TOC links, and
  // `/workspace/...` links all stay inside the app without clobbering `#/bot/<id>`.
  const anchor = e.target.closest("a[href]");
  if (anchor) {
    const rawHref = (anchor.getAttribute("href") || "").trim();
    if (anchor.classList.contains("md-heading-anchor")) {
      e.preventDefault();
      const heading = anchor.closest("h1, h2, h3, h4, h5, h6");
      const slug = anchor.dataset.mdPermalink || (heading && heading.dataset.mdSlug) || "";
      if (heading) scrollAndFlashHeading(heading);
      const inViewer = Boolean(anchor.closest(".ws-md-rendered"));
      if (inViewer) {
        const pod = selectedPod();
        const ws = pod && getWsState(pod.id);
        const pane = $("#workspace-pane");
        if (pod && ws && ws.filePath) {
          ws.anchor = slug;
          if (pane) updateFileToolbarBadge(pane, ws);
          const host = workspaceFilesHost();
          if (host) host.dataset.signature = wsSignature(pod, ws);
        }
        copyPermalinkBestEffort(ws && ws.filePath && slug ? `${ws.filePath}#${slug}` : slug ? `#${slug}` : "");
      } else if (slug) {
        copyPermalinkBestEffort(`#${slug}`);
      }
      return;
    }
    if (rawHref === "#") {
      e.preventDefault();
      const mdWrap = anchor.closest(".ws-md-wrap");
      if (mdWrap) mdWrap.scrollTop = 0;
      return;
    }
    if (rawHref.startsWith("#") && !rawHref.startsWith("#/") && rawHref.length > 1) {
      e.preventDefault();
      const mdRoot =
        anchor.closest(
          ".ws-md-rendered, .msg-content, .checkpoint-summary, .user-bubble, .event-card-body, .msg-body, .interview-q-text, .alert-banner-msg, .alert-card-body"
        ) || anchor.parentElement;
      const targetHeading = findHeadingByAnchor(mdRoot, rawHref);
      if (targetHeading) {
        scrollAndFlashHeading(targetHeading);
        if (anchor.closest(".ws-md-rendered")) {
          const pod = selectedPod();
          const ws = pod && getWsState(pod.id);
          const pane = $("#workspace-pane");
          if (pod && ws && ws.filePath) {
            ws.anchor = targetHeading.dataset.mdSlug || normalizeAnchorInput(rawHref);
            if (pane) updateFileToolbarBadge(pane, ws);
            const host = workspaceFilesHost();
            if (host) host.dataset.signature = wsSignature(pod, ws);
          }
        }
      } else if (anchor.closest(".ws-md-rendered")) {
        const lm = rawHref.match(/^#L(\d+)(?:-L?(\d+))?$/i);
        const pod = selectedPod();
        const ws = pod && getWsState(pod.id);
        if (lm && pod && ws && ws.filePath) {
          const sl = parseInt(lm[1], 10) || 0;
          const el2 = lm[2] ? parseInt(lm[2], 10) || sl : sl;
          openWorkspaceTarget(pod.id, ws.filePath, { startLine: sl, endLine: el2, reveal: true });
        }
      }
      return;
    }
    const parsed = parseWorkspaceHref(rawHref);
    if (parsed) {
      e.preventDefault();
      const pod = selectedPod();
      if (pod) {
        openWorkspaceTarget(pod.id, parsed.path, {
          startLine: parsed.startLine,
          endLine: parsed.endLine,
          anchor: parsed.anchor || "",
          reveal: true,
        });
      }
      return;
    }
  }
  // Selecting/copying text or toggling <details> inside a task deliverable
  // output block must never trigger the card's select-bot navigation.
  if (e.target.closest(".task-event-output")) return;
  const el = e.target.closest("[data-action]");
  if (!el) return;
  const action = el.dataset.action;
  switch (action) {
    case "close-modal":
      closeModal();
      break;
    case "toggle-sidebar":
      toggleSidebar();
      break;
    case "open-sidebar":
      if (sidebarCollapsed()) setSidebarCollapsed(false);
      break;
    case "scroll-latest":
      scrollToLatest();
      break;
    case "disconnect-retry":
      void attemptSSEReconnect({ resetBackoff: true });
      break;
    case "disconnect-reload":
      location.reload();
      break;
    case "jump-turn-prev":
      jumpUserTurn(-1);
      break;
    case "jump-turn-next":
      jumpUserTurn(1);
      break;
    // /workspace File Browser & Viewer (and Pod-wide tmux Terminal)
    case "toggle-pane-menu":
      togglePaneMenu();
      break;
    case "set-mobile-pane": {
      closePaneMenu();
      setMobileActivePane(el.dataset.pane);
      break;
    }
    case "set-workspace-view":
      setWorkspaceView(el.dataset.view || "hidden");
      break;
    case "toggle-workspace-split-orientation":
      toggleWorkspaceSplitOrientation();
      break;
    case "pod-preview-reload":
      reloadPodPreview();
      break;
    case "pod-preview-open-tab":
      void openPodPreviewTab();
      break;
    case "pod-preview-toggle-bookmarks":
      togglePodPreviewBookmarks();
      break;
    case "pod-preview-open-bookmark":
      openPodPreviewBookmark(el.dataset.bookmarkId);
      break;
    case "pod-preview-delete-bookmark":
      void deletePodPreviewBookmark(el.dataset.bookmarkId);
      break;
    case "open-pod-terminal": {
      const podId = el.dataset.podId;
      const pod = state.pods.find((x) => x.id === podId);
      if (!pod) break;
      const selPod = selectedPod();
      if (!selPod || selPod.id !== podId) {
        const bot = activePodBots(pod)[0];
        if (bot) selectBot(bot.id);
      }
      setWorkspaceView("terminal", { force: true });
      break;
    }
    case "term-start": {
      const pod = state.pods.find((x) => x.id === el.dataset.podId) || selectedPod();
      if (pod) connectPodTerminal(pod, "start");
      break;
    }
    case "term-reattach": {
      const pod = state.pods.find((x) => x.id === el.dataset.podId) || selectedPod();
      if (pod) connectPodTerminal(pod, "attach");
      break;
    }
    case "term-detach": {
      const pod = state.pods.find((x) => x.id === el.dataset.podId) || selectedPod();
      if (pod) detachPodTerminal(pod);
      break;
    }
    case "term-destroy-prompt":
    case "term-stop": {
      const pod = state.pods.find((x) => x.id === el.dataset.podId) || selectedPod();
      if (pod) openDestroyPodTerminalModal(pod);
      break;
    }
    case "term-destroy-confirm": {
      const pod = state.pods.find((x) => x.id === el.dataset.podId) || selectedPod();
      closeModal();
      if (pod) void stopPodTerminal(pod);
      break;
    }
    case "term-reup-unlock":
    case "pod-extend-unlock": {
      const pod = state.pods.find((x) => x.id === el.dataset.podId) || selectedPod();
      if (pod) void reupPodUnlock(pod, e.shiftKey ? 24 : 0);
      break;
    }
    case "pod-extend-unlock-24h": {
      const pod = state.pods.find((x) => x.id === el.dataset.podId) || selectedPod();
      if (pod) void reupPodUnlock(pod, 24);
      break;
    }
    case "ws-open-dir": {
      const pod = selectedPod();
      if (pod) openWorkspaceTarget(pod.id, el.dataset.path || "/workspace", { isDir: true });
      break;
    }
    case "ws-toggle-dir": {
      const pod = selectedPod();
      if (pod) {
        void toggleWorkspaceFolder(pod.id, el.dataset.path || "");
        openWorkspaceDirectory(pod.id, el.dataset.path || "");
      }
      break;
    }
    case "ws-collapse-all": {
      const pod = selectedPod();
      if (pod) collapseAllWorkspaceFolders(pod.id);
      break;
    }
    case "ws-close-file": {
      const pod = selectedPod();
      const ws = pod && getWsState(pod.id);
      if (ws) {
        closeWorkspaceFile(ws);
        if (isNarrowWorkspace()) popMobileWsLayers(Infinity);
        renderWorkspacePaneIfVisible(pod.id);
      }
      break;
    }
    case "ws-toggle-tree": {
      const pod = selectedPod();
      const ws = pod && getWsState(pod.id);
      const pane = $("#workspace-pane");
      if (ws) {
        ws.showTreeInCompactViewer = !ws.showTreeInCompactViewer;
        if (isNarrowWorkspace() && state.mobileActivePane === "files") {
          if (ws.showTreeInCompactViewer) pushMobileBackLayer("ws");
          else popMobileWsLayers(1);
        }
        if (pane) applyWorkspacePaneClasses(pane, pod, ws);
        renderWorkspaceTreeIfVisible(pod.id);
        const host = workspaceFilesHost();
        if (host) flushPendingViewerTargetScroll(host, ws);
      }
      break;
    }
    case "ws-open-file": {
      const pod = selectedPod();
      if (pod) openWorkspaceTarget(pod.id, el.dataset.path || "", { reveal: false });
      break;
    }
    case "ws-refresh": {
      const pod = selectedPod();
      const ws = pod && getWsState(pod.id);
      if (pod && ws) {
        ws.dirEntries.clear();
        ws.dirErrors.clear();
        ws.hydratedTree = false;
        void hydrateWorkspaceTree(pod.id, { force: true });
        if (ws.filePath) {
          loadWorkspaceFile(pod.id, ws.filePath, {
            startLine: ws.startLine,
            endLine: ws.endLine,
            anchor: ws.anchor,
            mdView: ws.mdView,
            preserveCompactTree: true,
            forceReload: true,
          });
        }
        if (ws.dirPath) void ensureWorkspaceDir(pod.id, ws.dirPath);
      }
      break;
    }
    case "ws-set-md-view": {
      const pod = selectedPod();
      const ws = pod && getWsState(pod.id);
      if (ws) {
        ws.mdView = el.dataset.view === "raw" ? "raw" : "rendered";
        if ((ws.mdView === "raw" && ws.startLine > 0) || (ws.mdView === "rendered" && ws.anchor)) {
          ws._needsTargetScroll = true;
        }
        renderWorkspaceViewerIfVisible(pod.id);
      }
      break;
    }
    case "ws-copy": {
      const pod = selectedPod();
      const ws = pod && getWsState(pod.id);
      if (ws && ws.file && ws.file.content) copyToClipboard(ws.file.content);
      break;
    }
    case "ws-click-line": {
      const pod = selectedPod();
      const ws = pod && getWsState(pod.id);
      if (!ws) break;
      const n = parseInt(el.dataset.line, 10) || 0;
      if (!n) break;
      ws.anchor = "";
      if (e.shiftKey && ws.startLine > 0) {
        if (n >= ws.startLine) ws.endLine = n;
        else {
          ws.endLine = ws.startLine;
          ws.startLine = n;
        }
      } else {
        ws.startLine = n;
        ws.endLine = n;
      }
      const pane = $("#workspace-pane");
      if (pane) {
        pane.querySelectorAll(".fv-line").forEach((line) => {
          const ln = parseInt(line.id.slice("fv-line-".length), 10);
          const hl = ws.startLine > 0 && ln >= ws.startLine && ln <= (ws.endLine || ws.startLine);
          line.classList.toggle("highlighted", hl);
        });
        updateFileToolbarBadge(pane, ws);
        const host = workspaceFilesHost();
        if (host && pod) host.dataset.signature = wsSignature(pod, ws);
      }
      break;
    }
    case "ws-clear-highlight": {
      const pod = selectedPod();
      const ws = pod && getWsState(pod.id);
      if (ws) {
        ws.startLine = 0;
        ws.endLine = 0;
        ws.anchor = "";
        ws._needsTargetScroll = false;
        const pane = $("#workspace-pane");
        if (pane) {
          pane.querySelectorAll(".fv-line").forEach((line) => line.classList.remove("highlighted", "target-flash"));
          pane.querySelectorAll(".md-heading.target-flash").forEach((h) => h.classList.remove("target-flash"));
          updateFileToolbarBadge(pane, ws);
          const host = workspaceFilesHost();
          if (host && pod) host.dataset.signature = wsSignature(pod, ws);
        }
      }
      break;
    }
    case "ws-jump-highlight": {
      const pod = selectedPod();
      const ws = pod && getWsState(pod.id);
      const pane = $("#workspace-pane");
      if (ws && pane) {
        scrollViewerToActiveTarget(pane, ws, { flash: true });
      }
      break;
    }
    case "ws-open-target": {
      const pod = selectedPod();
      if (pod) {
        const t = splitShowFilePathTarget(
          el.dataset.path || "",
          parseInt(el.dataset.startLine, 10) || 0,
          parseInt(el.dataset.endLine, 10) || 0,
          el.dataset.anchor || ""
        );
        if (t.path) {
          openWorkspaceTarget(pod.id, t.path, {
            startLine: t.startLine,
            endLine: t.endLine,
            anchor: t.anchor,
            reveal: true,
          });
        }
      }
      break;
    }
    case "ws-open-image":
      openImageLightbox(el.dataset.src);
      break;
    case "ws-gallery-order": {
      const pod = selectedPod();
      const ws = pod && getWsState(pod.id);
      if (!ws) break;
      ws.galleryOrder = ws.galleryOrder === "asc" ? "desc" : "asc";
      persistWorkspaceGalleryPrefs(ws);
      renderWorkspaceViewerIfVisible(pod.id);
      break;
    }
    case "ws-gallery-zoom-step": {
      const pod = selectedPod();
      const ws = pod && getWsState(pod.id);
      if (!ws) break;
      const delta = parseInt(el.dataset.delta, 10) || 0;
      ws.galleryZoom = clampWorkspaceGalleryZoom((ws.galleryZoom || 168) + delta);
      persistWorkspaceGalleryPrefs(ws);
      const scroll = document.querySelector(".ws-dir-gallery-scroll");
      if (scroll) scroll.style.setProperty("--ws-thumb-size", ws.galleryZoom + "px");
      const slider = document.querySelector(".ws-gallery-zoom-slider");
      if (slider) slider.value = String(ws.galleryZoom);
      break;
    }
    case "toggle-user-menu":
      toggleUserMenu();
      break;
    case "open-logs":
      closeUserMenu();
      openLogsModal();
      break;
    case "open-demos":
      // Demos run in their own tab against an in-page pretend server, so they
      // never touch this session's Pods, bots or settings (see web/demo.js).
      closeUserMenu();
      window.open(`${location.pathname}?demo`, "_blank", "noopener");
      break;
    case "refresh-logs":
      refreshLogs().then(() => {
        const listEl = $("#logs-modal-list");
        if (listEl) listEl.innerHTML = renderLogItems();
      });
      break;
    case "clear-logs":
      clearLogs();
      break;
    case "global-skills":
      closeUserMenu();
      openGlobalSkills();
      break;
    case "open-security":
      closeUserMenu();
      openSecurityModal();
      break;
    case "open-account-profile":
      closeUserMenu();
      void openAccountProfileModal();
      break;
    case "open-admin-users":
      closeUserMenu();
      void openAdminUsersModal();
      break;
    case "copy-admin-link": {
      const inp = $("#admin-generated-url");
      if (inp && inp.value) copyToClipboard(inp.value);
      break;
    }
    case "admin-delete-invite":
      if (el.dataset.inviteId) void revokeAdminInvite(el.dataset.inviteId);
      break;
    case "admin-edit-user":
      if (el.dataset.userId) openAdminEditUserModal(el.dataset.userId);
      break;
    case "admin-recovery-link":
      if (el.dataset.userId) void mintAdminRecoveryLink(el.dataset.userId);
      break;
    case "admin-revoke-user-sessions":
      if (el.dataset.userId) void revokeAdminUserSessions(el.dataset.userId);
      break;
    case "sign-out":
      closeUserMenu();
      void signOut();
      break;
    case "open-image-settings":
      closeUserMenu();
      void openAccountImageSettingsModal();
      break;
    case "open-notifications":
      closeUserMenu();
      void openNotificationsModal();
      break;
    case "open-ssh-access":
      closeUserMenu();
      void openSSHAccessModal();
      break;
    case "chat-zoom-dec":
      applyChatTextScale(chatTextScale - 0.1, { persist: true, showHud: true });
      break;
    case "chat-zoom-inc":
      applyChatTextScale(chatTextScale + 0.1, { persist: true, showHud: true });
      break;
    case "chat-zoom-reset":
      applyChatTextScale(1, { persist: true, showHud: true });
      break;
    case "generate-pair-code":
      void generatePairCode();
      break;
    case "copy-pair-code":
      copyToClipboard(notifPairState.code || "");
      break;
    case "generate-ssh-pair-code":
      void generateSSHPairCode();
      break;
    case "copy-ssh-pair-code":
      copyToClipboard(sshPairState.code || "");
      break;
    case "revoke-ssh-client":
      void revokeSSHClient(el.dataset.clientId || "");
      break;
    case "delete-ssh-key":
      void deleteSSHKey(el.dataset.keyId || "");
      break;
    case "send-test-push":
      void sendTestPush(el.dataset.deviceId || "");
      break;
    case "remove-push-device":
      void removePushDevice(el.dataset.deviceId || "");
      break;
    case "open-tts-pronunciations":
      closeUserMenu();
      closeComposerMenus();
      void openTtsPronunciationsModal();
      break;
    case "add-tts-pron-row": {
      const host = $("#tts-pron-rows");
      if (!host) break;
      const tmp = document.createElement("div");
      tmp.innerHTML = renderTtsPronunciationRow({ term: "", spoken: "" }).trim();
      const row = tmp.firstElementChild;
      if (row) {
        host.appendChild(row);
        syncTtsPronunciationEmptyState();
        const inp = row.querySelector('[name="pron_term"]');
        if (inp) inp.focus();
      }
      break;
    }
    case "remove-tts-pron-row": {
      const row = el.closest(".tts-pron-row");
      if (row) {
        row.remove();
        syncTtsPronunciationEmptyState();
      }
      break;
    }
    case "preview-tts-pron-row": {
      const row = el.closest(".tts-pron-row");
      if (!row) break;
      const spoken = String((row.querySelector('[name="pron_spoken"]') || {}).value || "").trim();
      const term = String((row.querySelector('[name="pron_term"]') || {}).value || "").trim();
      const sample = spoken || term;
      if (!sample) {
        toast("Enter a phonetic pronunciation to preview", "error");
        break;
      }
      const sel = selectedBot();
      playTtsCustomText(sample, (sel && sel.tts_voice) || "", { skipPronunciations: Boolean(spoken) });
      break;
    }
    case "reset-tts-pron-defaults": {
      const host = $("#tts-pron-rows");
      if (!host) break;
      host.innerHTML = (cachedTtsPronunciationDefaults || DEFAULT_TTS_PRONUNCIATIONS)
        .map((r) => renderTtsPronunciationRow(r))
        .join("");
      syncTtsPronunciationEmptyState();
      toast("Restored default rules — click Save Guide to apply");
      break;
    }
    case "clear-account-image-key":
      void clearAccountImageKey();
      break;
    case "clear-ge-texture": {
      const texInp = $("#bot-ge-texture");
      if (texInp) {
        texInp.value = "";
        texInp.dispatchEvent(new Event("change"));
      }
      break;
    }
    case "clear-ge-torso-texture": {
      const texInp = $("#bot-ge-torso-texture");
      if (texInp) {
        texInp.value = "";
        texInp.dispatchEvent(new Event("change"));
      }
      break;
    }
    case "generate-bot-ge-texture": {
      if (el.dataset.botId) void generateBotGoldeneyeTexture(el.dataset.botId);
      break;
    }
    case "generate-bot-ge-torso-texture": {
      if (el.dataset.botId) void generateBotGoldeneyeTorsoTexture(el.dataset.botId);
      break;
    }
    case "align-bot-ge-texture": {
      if (el.dataset.botId) void alignBotGoldeneyeTexture(el.dataset.botId);
      break;
    }
    case "randomize-ratchet-avatar": {
      const form = $('#modal-root form[data-form="bot"]');
      if (!form) break;
      const themeSel = form.querySelector("#bot-rat-theme");
      const headSel = form.querySelector("#bot-rat-head-shape");
      const torsoSel = form.querySelector("#bot-rat-torso-shape");
      const chestSel = form.querySelector("#bot-rat-chest-style");
      const colorsWrap = form.querySelector(".rat-swatches");
      if (themeSel) themeSel.value = pickRandomRatchetTheme();
      if (headSel) headSel.value = RATCHET_HEAD_SHAPES[Math.floor(Math.random() * RATCHET_HEAD_SHAPES.length)].id;
      if (torsoSel) torsoSel.value = RATCHET_TORSO_SHAPES[Math.floor(Math.random() * RATCHET_TORSO_SHAPES.length)].id;
      if (chestSel) chestSel.value = RATCHET_CHEST_STYLES[Math.floor(Math.random() * RATCHET_CHEST_STYLES.length)].id;
      if (colorsWrap && themeSel) {
        const theme = RATCHET_THEMES.find((t) => t.id === themeSel.value);
        colorsWrap.dataset.customColors = "0";
        if (theme) {
          for (const inp of colorsWrap.querySelectorAll("input[data-rat-color]")) {
            const hex = theme[inp.dataset.ratColor + "Hex"];
            if (hex) inp.value = hex;
          }
        }
      }
      const iconBox = form.querySelector("#bot-rat-icon-box");
      const svgBox = form.querySelector("#bot-rat-svg-box");
      if (iconBox && chestSel) iconBox.hidden = chestSel.value !== "icon";
      if (svgBox && chestSel) svgBox.hidden = chestSel.value !== "svg";
      syncBotModalAvatarPreview();
      break;
    }
    case "reset-ratchet-colors": {
      const form = $('#modal-root form[data-form="bot"]');
      const themeSel = form && form.querySelector("#bot-rat-theme");
      const colorsWrap = form && form.querySelector(".rat-swatches");
      if (themeSel && colorsWrap) {
        const theme = RATCHET_THEMES.find((t) => t.id === themeSel.value);
        colorsWrap.dataset.customColors = "0";
        if (theme) {
          for (const inp of colorsWrap.querySelectorAll("input[data-rat-color]")) {
            const hex = theme[inp.dataset.ratColor + "Hex"];
            if (hex) inp.value = hex;
          }
        }
      }
      syncBotModalAvatarPreview();
      break;
    }
    case "pick-ratchet-icon": {
      const form = $('#modal-root form[data-form="bot"]');
      const sel = form && form.querySelector("#bot-rat-chest-icon");
      if (sel && el.dataset.iconId) {
        sel.value = el.dataset.iconId;
        form.querySelectorAll(".rat-icon-pill").forEach((p) => p.classList.toggle("active", p.dataset.iconId === el.dataset.iconId));
        syncBotModalAvatarPreview();
      }
      break;
    }
    case "upload-ratchet-svg": {
      const fileInp = $("#bot-rat-svg-file");
      if (fileInp) fileInp.click();
      break;
    }
    case "clear-ratchet-svg": {
      const ta = $("#bot-rat-chest-svg");
      if (ta) {
        ta.value = "";
        ta.dispatchEvent(new Event("input"));
      }
      break;
    }
    case "ws-export": {
      const pod = state.pods.find((x) => x.id === el.dataset.podId) || selectedPod();
      if (pod) void exportWorkspace(pod);
      break;
    }
    case "ws-upload-pick": {
      const pod = selectedPod();
      if (!pod || isPodLocked(pod)) break;
      const input = document.createElement("input");
      input.type = "file";
      input.multiple = true;
      input.style.display = "none";
      input.addEventListener("change", () => {
        const rawFiles = [...(input.files || [])];
        if (rawFiles.length) void uploadDroppedItemsToWorkspace(pod, "/workspace", { entries: [], rawFiles });
        input.remove();
      });
      document.body.appendChild(input);
      input.click();
      break;
    }
    case "pod-export-workspace": {
      const pod = state.pods.find((x) => x.id === el.dataset.podId);
      if (pod) void exportWorkspace(pod);
      break;
    }
    case "open-decrypt-archive":
      void openDecryptFidoArchiveModal();
      break;
    case "open-unlock-pod":
      openUnlockPodModal(el.dataset.podId);
      break;
    case "lock-pod":
      lockPod(el.dataset.podId);
      break;
    case "unlock-touch-again":
      if (unlockModalPodId) void triggerWebAuthnPodUnlock(unlockModalPodId);
      break;
    case "unlock-switch-mode": {
      unlockModalMode = el.dataset.mode || "recovery";
      const up = state.pods.find((x) => x.id === unlockModalPodId);
      const mb = $("#modal-root .modal-body");
      if (up && mb) {
        mb.innerHTML = renderUnlockPodBody(up);
        if (unlockModalMode === "webauthn") {
          const btn = $("#unlock-touch-btn");
          if (btn) btn.focus();
        } else {
          const inp = $("#unlock-recovery-input");
          if (inp) inp.focus();
        }
      }
      break;
    }
    case "copy-recovery-key":
      if (state.oneTimeRecoveryKey) copyToClipboard(state.oneTimeRecoveryKey);
      break;
    case "download-recovery-key":
      if (state.oneTimeRecoveryKey) {
        const domain = sanitizeArchiveDomain(window.location.hostname || "localhost");
        const user = (state.me && state.me.user) || "ratchet";
        const safeAccount =
          String(user)
            .trim()
            .replace(/[^a-zA-Z0-9@._+-]+/g, "-")
            .replace(/^[-.]+|[-.]+$/g, "") || "ratchet";
        downloadText(
          `${domain}-${safeAccount}-vault-recovery-key.txt`,
          `Ratchet Zero-Knowledge Vault Offline Recovery Key\nDomain: ${domain}\nAccount: ${user}\nGenerated: ${new Date().toISOString()}\n\n${state.oneTimeRecoveryKey}\n\nKeep this file in an offline password manager or safe. Ratchet never stores a copy.\n`,
          "text/plain"
        );
      }
      break;
    case "dismiss-recovery-banner":
      state.oneTimeRecoveryKey = "";
      void reloadSecurityModalBody($("#modal-root"));
      break;
    case "upgrade-webauthn-touch":
      upgradeWebAuthnTouchOnly();
      break;
    case "delete-webauthn-key":
      deleteWebAuthnKey(el.dataset.credId);
      break;
    case "enable-vault-key":
      void enableVaultOnKey(el.dataset.credId);
      break;
    case "revoke-session":
      void revokeSession(el.dataset.sessionId || "");
      break;
    case "sign-out-others":
      void signOutOtherDevices();
      break;
    case "rotate-recovery-key":
      rotateRecoveryKey();
      break;
    case "new-pod":
      openPodModal(null);
      break;
    case "toggle-pod":
      togglePod(el.dataset.podId);
      break;
    case "pod-settings": {
      const p = state.pods.find((x) => x.id === el.dataset.podId);
      if (p) openPodModal(p);
      break;
    }
    case "select-bot": {
      selectBot(el.dataset.botId);
      const closingDrawer = isMobileDrawerViewport() && !sidebarCollapsed();
      const closingPane = isNarrowWorkspace() && state.mobileActivePane !== "chat";
      if (closingDrawer && closingPane) {
        setSidebarCollapsed(true, { skipHistory: true });
        setMobileActivePane("chat", { skipHistory: true });
        popMobileBackPredicate((k) => k === "drawer" || k === "pane" || k === "ws");
      } else if (closingDrawer) {
        setSidebarCollapsed(true);
      } else if (closingPane) {
        setMobileActivePane("chat");
      }
      break;
    }
    case "toggle-closed-tasks": {
      const key = closedTasksKey(el.dataset.botId);
      storageSet(key, storageGet(key) === "1" ? "0" : "1");
      renderSidebar();
      break;
    }
    case "new-bot": {
      const p = state.pods.find((x) => x.id === el.dataset.podId);
      if (p && isPodLocked(p)) {
        openUnlockPodModal(p.id);
        break;
      }
      openBotModal(null, el.dataset.podId);
      break;
    }
    case "bot-settings": {
      const b = findBot(el.dataset.botId);
      if (b) openBotModal(b, b.pod_id);
      break;
    }
    case "bot-menu":
      openBotMenu(el);
      break;
    case "task-menu":
      openTaskMenu(el);
      break;
    case "new-task": {
      const b = findBot(el.dataset.botId);
      if (b) openNewTaskModal(b);
      break;
    }
    case "bot-menu-archive": {
      const b = findBot(el.dataset.botId);
      if (b && !b.archived && confirm(`Archive bot "${botLabel(b)}"? It will be hidden from the sidebar and paused from turns and schedules.`)) {
        void setBotArchived(b.id, true);
      }
      break;
    }
    case "bot-menu-unarchive":
      void setBotArchived(el.dataset.botId, false);
      break;
    case "task-rename": {
      const t = findBot(el.dataset.taskId);
      if (t) openRenameTaskModal(t);
      break;
    }
    case "task-close":
      void taskCloseAction(el.dataset.taskId);
      break;
    case "task-reopen":
      void taskReopenAction(el.dataset.taskId);
      break;
    case "task-delete":
      void taskDeleteAction(el.dataset.taskId);
      break;
    case "parent-settings": {
      const p = findBot(el.dataset.botId);
      if (p) openBotModal(p, p.pod_id);
      break;
    }
    case "pod-bot-open-settings": {
      const b = findBot(el.dataset.botId);
      if (b) openBotModal(b, el.dataset.podId || b.pod_id, { fromPodBots: true });
      break;
    }
    case "back-to-pod-bots": {
      const p = state.pods.find((x) => x.id === el.dataset.podId);
      if (p) openPodModal(p, { initialTab: "bots" });
      break;
    }
    case "set-bot-archived":
      void setBotArchived(el.dataset.botId, el.dataset.archived === "1");
      break;
    case "archive-bot-from-modal":
      void setBotArchived(el.dataset.botId, true, { fromModal: true, returnToPodBots: el.dataset.fromPodBots === "1" });
      break;
    case "unarchive-bot-from-modal":
      void setBotArchived(el.dataset.botId, false, { fromModal: true, returnToPodBots: el.dataset.fromPodBots === "1" });
      break;
    case "delete-archived-bot":
      void deleteBot(el.dataset.botId);
      break;
    case "schedules":
    case "open-active-schedules": {
      void openActiveSchedulesModal(el.dataset.botId);
      break;
    }
    case "compact":
      compactBot(el.dataset.botId);
      break;
    case "stop":
      stopBot(el.dataset.botId);
      break;
    case "resume-hops":
      resumeHops(el.dataset.botId);
      break;
    case "load-older":
      loadThread(el.dataset.botId, { older: true });
      break;
    case "toggle-checkpoint":
      toggleCheckpoint(el);
      break;
    case "toggle-collapse":
      toggleCollapse(el);
      break;
    case "toggle-thought": {
      const key = el.dataset.key;
      if (state.openThoughts.has(key)) state.openThoughts.delete(key);
      else state.openThoughts.add(key);
      persistOpenThoughts();
      const bot = selectedBot();
      if (bot) updateThreadTimeline(bot, selectedPod());
      break;
    }
    case "toggle-activity": {
      const key = el.dataset.key;
      if (state.openGroups.has(key)) state.openGroups.delete(key);
      else state.openGroups.add(key);
      persistOpenGroups();
      const bot = selectedBot();
      if (bot) updateThreadTimeline(bot, selectedPod());
      break;
    }
    case "toggle-activity-tall": {
      state.tallDrawers = !state.tallDrawers;
      persistTallDrawers();
      const bot = selectedBot();
      if (bot) updateThreadTimeline(bot, selectedPod());
      break;
    }
    case "toggle-tool-fail": {
      const key = el.dataset.key;
      if (!key) break;
      if (state.openToolFailures.has(key)) state.openToolFailures.delete(key);
      else state.openToolFailures.add(key);
      const bot = selectedBot();
      if (bot) updateThreadTimeline(bot, selectedPod(), { scroll: "keep" });
      break;
    }
    case "pod-tab":
      switchTab(el);
      break;
    case "bot-tab":
      switchTab(el);
      break;
    case "reset-vm":
      resetVM(el.dataset.podId);
      break;
    case "open-pod-top":
      openPodTopModal(el.dataset.podId);
      break;
    case "pod-top-pause":
      podTop.paused = !podTop.paused;
      renderPodTopUI();
      break;
    case "pod-top-sort":
      podTop.sort = el.dataset.sort;
      $$(".pod-top-sorts .btn", $("#modal-root")).forEach((b) => {
        const active = b.dataset.sort === podTop.sort;
        b.classList.toggle("primary", active);
        b.classList.toggle("ghost", !active);
      });
      renderPodTopTableOnly();
      break;
    case "pod-top-refresh":
      fetchPodTop(podTop.podId);
      break;
    case "binaries-refresh":
      loadPodBinariesPane(el.dataset.podId, $("#modal-root"), { wake: false });
      break;
    case "binaries-wake":
      loadPodBinariesPane(el.dataset.podId, $("#modal-root"), { wake: true });
      break;
    case "binaries-set-origin":
      podBinariesUI.origin = el.dataset.origin || "all";
      renderBinariesResults();
      break;
    case "binaries-set-dir":
      podBinariesUI.dirFilter = el.dataset.dir === podBinariesUI.dirFilter ? "" : el.dataset.dir || "";
      renderBinariesResults();
      break;
    case "binaries-clear-dir":
      podBinariesUI.dirFilter = "";
      renderBinariesResults();
      break;
    case "binaries-filter-query": {
      podBinariesUI.query = el.dataset.query || "";
      const binSearch = $("#modal-root #pod-binaries-search");
      if (binSearch) binSearch.value = podBinariesUI.query;
      renderBinariesResults();
      break;
    }
    case "binaries-show-all-system":
      podBinariesUI.showAllSystem = true;
      renderBinariesResults();
      break;
    case "kill-pod-pid": {
      const signal = e.shiftKey ? "KILL" : el.dataset.signal || "TERM";
      killPodPid(el, el.dataset.pid, signal);
      break;
    }
    case "copy-webhook":
      copyToClipboard(el.dataset.url);
      break;
    case "delete-webhook":
      deleteWebhook(el.dataset.webhookId);
      break;
    case "delete-schedule":
      deleteSchedule(el.dataset.scheduleId, el.dataset.botId);
      break;
    case "update-source":
      updateSource(el.dataset.sourceId);
      break;
    case "delete-source":
      deleteSource(el.dataset.sourceId);
      break;
    case "delete-pod":
      deletePod(el.dataset.podId);
      break;
    case "delete-bot":
      deleteBot(el.dataset.botId);
      break;
    // Composer & media
    case "toggle-attach-menu":
      toggleComposerMenu("composer-attach-menu", "composer-plus-btn");
      break;
    case "toggle-input-settings":
      toggleComposerMenu("composer-settings-menu", "composer-settings-btn");
      break;
    case "open-draw":
      closeComposerMenus();
      openDrawStudio();
      break;
    case "open-image-picker": {
      closeComposerMenus();
      const fi = $("#composer-file");
      if (fi) fi.click();
      break;
    }
    case "open-file-picker": {
      closeComposerMenus();
      const gfi = $("#composer-generic-file");
      if (gfi) gfi.click();
      break;
    }
    case "start-interview":
      startInterview();
      break;
    case "voice-toggle":
      toggleVoice();
      break;
    case "voice-auto-send":
      setVoiceAutoSend(!voiceAutoSend());
      updateVoiceAutoSendButton();
      renderVoiceUI();
      if (e.detail > 0 && typeof el.blur === "function") el.blur();
      break;
    case "voice-push-to-talk":
      setPushToTalk(!pushToTalkEnabled());
      updatePushToTalkButton();
      if (e.detail > 0 && typeof el.blur === "function") el.blur();
      break;
    case "bot-tts-toggle": {
      const botId = el.dataset.botId;
      const bot = findBot(botId);
      if (!bot) break;
      unlockTtsAudioContext(); // synchronous in the click gesture
      const next = !Boolean(bot.tts_enabled);
      bot.tts_enabled = next;
      if (!next) cancelBotSpeech(botId);
      updateComposerSettingsMenu();
      renderSidebar();
      api(`/api/bots/${encodeURIComponent(botId)}/tts`, { method: "POST", body: { tts_enabled: next } }).catch((err) => {
        bot.tts_enabled = !next;
        cancelBotSpeech(botId);
        updateComposerSettingsMenu();
        renderSidebar();
        toast(err.message, "error");
      });
      break;
    }
    case "open-bot-voice-settings": {
      closeComposerMenus();
      const botId = el.dataset.botId;
      const bot = findBot(botId);
      if (bot) {
        openBotModal(bot, bot.pod_id);
        setTimeout(() => {
          const avatarTab = document.querySelector('#modal-root .tab[data-tab="avatar"]');
          if (avatarTab) switchTab(avatarTab);
          const sel = $("#bot-tts-voice-select");
          if (sel) sel.focus();
        }, 0);
      }
      break;
    }
    case "preview-bot-voice": {
      unlockTtsAudioContext(); // synchronous in the click gesture
      if (ttsPlayer.current && ttsPlayer.current.kind === "preview") {
        stopTtsPlayback();
        break;
      }
      const sel = $("#bot-tts-voice-select");
      const voice = sel ? sel.value : "";
      const nameInp = $("#bot-display-name-input") || $("#bot-name-input");
      const displayName = nameInp ? nameInp.value : "";
      const avatarSel = $("#bot-avatar-head-select");
      const headId = avatarSel ? avatarSel.value : "";
      playTtsPreview(voice, displayName, headId);
      break;
    }
    case "tts-stop":
      stopTtsPlayback();
      break;
    case "open-speech-history": {
      const botId = el.dataset.botId || state.selectedBotId || "";
      if (botId) openSpeechHistoryModal(botId);
      break;
    }
    case "load-older-speech": {
      const botId = el.dataset.botId || state.speechHistoryModalBotId;
      if (botId) void loadOlderSpeechHistory(botId);
      break;
    }
    case "audition-speech":
      auditionSpeechFromEl(el);
      break;
    case "voice-cancel":
      finishVoice(false);
      break;
    case "voice-done":
      finishVoice(true);
      break;
    case "voice-interview-other":
      toggleVoice({ kind: "interview-other", interviewId: el.dataset.interviewId, qid: el.dataset.qid });
      break;
    case "voice-interview-notes":
      toggleVoice({ kind: "interview-notes", interviewId: el.dataset.interviewId });
      break;
    case "annotate-attachment": {
      const bot = selectedBot();
      const atts = getAttachments(bot.id);
      const att = atts[parseInt(el.dataset.index, 10)];
      if (att && att.url) openDrawStudio({ imageSrc: att.url });
      break;
    }
    case "remove-attachment": {
      const bot = selectedBot();
      const atts = getAttachments(bot.id);
      const removed = atts.splice(parseInt(el.dataset.index, 10), 1)[0];
      if (removed && removed.xhr) {
        try {
          removed.xhr.abort();
        } catch {
          /* ignored */
        }
      }
      updateComposerAttachments(bot);
      break;
    }
    case "copy-code": {
      const block = el.closest(".code-block");
      const code = block && block.querySelector("pre code");
      if (code) copyToClipboard(code.textContent);
      break;
    }
    case "visual-tab":
      switchVisualTab(el);
      break;
    case "expand-visual": {
      const card = el.closest(".visual-card");
      const svg = visualSVGString(card);
      if (svg) openSVGLightbox(svg);
      break;
    }
    case "download-svg": {
      const card = el.closest(".visual-card");
      const svg = visualSVGString(card);
      if (svg) downloadText(`diagram-${Date.now()}.svg`, svg, "image/svg+xml");
      break;
    }
    case "annotate-visual": {
      const card = el.closest(".visual-card");
      const svg = visualSVGString(card);
      if (svg) openDrawStudio({ imageSrc: "data:image/svg+xml;base64," + b64encode(svg) });
      break;
    }
    case "zoom-image":
      openImageLightbox(el.dataset.src);
      break;
    case "annotate-image":
      openDrawStudio({ imageSrc: el.dataset.src });
      break;
    // Interview
    case "interview-option":
      handleInterviewOption(el);
      break;
    case "interview-other":
      handleInterviewOther(el, e.target);
      break;
    case "interview-next":
      handleInterviewNav(el, 1);
      break;
    case "interview-back":
      handleInterviewNav(el, -1);
      break;
    case "interview-viewall":
      handleInterviewViewAll(el);
      break;
    case "interview-notes-toggle":
      handleInterviewNotesToggle(el);
      break;
    case "interview-skip":
      submitInterview(el.dataset.interviewId, { skipped: true });
      break;
    case "interview-skip-question":
      handleInterviewSkipQuestion(el);
      break;
    case "interview-jump-unresolved":
      handleInterviewJumpUnresolved(el);
      break;
    case "interview-submit":
      submitInterview(el.dataset.interviewId);
      break;
    // Zero-exposure secret input
    case "secret-toggle-reveal": {
      const sid = el.dataset.secretId;
      const p = findSecretPrompt(sid);
      if (!p) break;
      const d = getSecretDraft(p);
      d.reveal = !d.reveal;
      updateSecretCard(sid);
      break;
    }
    case "secret-toggle-multiline": {
      const sid = el.dataset.secretId;
      const p = findSecretPrompt(sid);
      if (!p) break;
      const d = getSecretDraft(p);
      d.multiline = !d.multiline;
      updateSecretCard(sid);
      break;
    }
    case "secret-submit":
      submitSecretPrompt(el.dataset.secretId);
      break;
    case "secret-cancel":
      submitSecretPrompt(el.dataset.secretId, { cancelled: true });
      break;
    // Explicit-dismissal chat alerts
    case "dismiss-bot-alert":
      dismissBotAlert(el.dataset.botId, el.dataset.alertId);
      break;
    case "jump-alert-msg":
      jumpToAlertMsg(el.dataset.seq);
      break;
    // Drawing studio
    case "draw-tool": {
      draw.tool = el.dataset.tool;
      $$(".draw-tool", $("#modal-root")).forEach((b) => b.classList.toggle("active", b === el));
      break;
    }
    case "draw-color": {
      draw.color = el.dataset.color;
      updateDrawColorActive();
      break;
    }
    case "draw-width": {
      draw.width = parseInt(el.dataset.width, 10);
      $$(".draw-width", $("#modal-root")).forEach((b) => b.classList.toggle("active", b === el));
      break;
    }
    case "draw-bg": {
      draw.bg = el.dataset.bg;
      $$(".draw-bg:not(.draw-grid)", $("#modal-root")).forEach((b) => b.classList.toggle("active", b === el));
      drawPaintBase();
      drawRender();
      break;
    }
    case "draw-grid":
      draw.showGrid = !draw.showGrid;
      $$(".draw-grid", $("#modal-root")).forEach((b) => b.classList.toggle("active", draw.showGrid));
      drawRender();
      break;
    case "draw-load-image": {
      const fi = $("#draw-file");
      if (fi) fi.click();
      break;
    }
    case "draw-undo":
      drawUndo();
      break;
    case "draw-redo":
      drawRedo();
      break;
    case "draw-clear":
      drawClear();
      break;
    case "draw-download":
      drawDownload();
      break;
    case "draw-attach":
      drawAttach();
      break;
  }
});

document.addEventListener("submit", (e) => {
  const form = e.target.closest("form[data-form]");
  if (!form) return;
  e.preventDefault();
  handleFormSubmit(form);
});

// Keyboard activation for clickable task_event card headers (role="button" divs):
// Enter/Space run the same delegated "select-bot" click.
document.addEventListener("keydown", (e) => {
  if (e.key !== "Enter" && e.key !== " " && e.key !== "Spacebar") return;
  const card = e.target.closest ? e.target.closest('.msg.task-event-card .task-event-head[role="button"][data-action="select-bot"]') : null;
  if (!card) return;
  e.preventDefault();
  card.click();
});

// Delegated gallery sort select (keeps the select's own change event simple).
document.addEventListener("change", (e) => {
  const sel = e.target.closest(".ws-gallery-sort-select");
  if (!sel) return;
  const pod = selectedPod();
  const ws = pod && getWsState(pod.id);
  if (!ws) return;
  const sortBy = sel.value;
  ws.gallerySort = sortBy;
  if (sortBy === "modified" || sortBy === "size") ws.galleryOrder = "desc";
  else if (sortBy === "name" || sortBy === "type") ws.galleryOrder = "asc";
  persistWorkspaceGalleryPrefs(ws);
  renderWorkspaceViewerIfVisible(pod.id);
});

// Delegated gallery zoom slider (live CSS var update — zero image flicker).
document.addEventListener("input", (e) => {
  const slider = e.target.closest(".ws-gallery-zoom-slider");
  if (!slider) return;
  const pod = selectedPod();
  const ws = pod && getWsState(pod.id);
  if (!ws) return;
  const val = clampWorkspaceGalleryZoom(parseInt(slider.value, 10));
  ws.galleryZoom = val;
  persistWorkspaceGalleryPrefs(ws);
  const scroll = document.querySelector(".ws-dir-gallery-scroll");
  if (scroll) scroll.style.setProperty("--ws-thumb-size", val + "px");
});

document.addEventListener("keydown", (e) => {
  const mod = e.ctrlKey || e.metaKey;
  if (mod && !e.shiftKey && (e.key === "b" || e.key === "B")) {
    e.preventDefault();
    toggleSidebar();
    return;
  }
  // Voice recording: Alt+M / Ctrl+Shift+M toggle, Enter to finish, Esc to cancel.
  const isM = e.code === "KeyM";
  const altM = e.altKey && !e.ctrlKey && !e.metaKey && !e.shiftKey && isM;
  const ctrlShiftM = e.ctrlKey && e.shiftKey && !e.altKey && !e.metaKey && isM;
  if ((altM || ctrlShiftM) && selectedBot()) {
    e.preventDefault();
    toggleVoice();
    return;
  }
  if (voice.state === "recording") {
    if (e.key === "Enter" && !(e.target && (e.target.tagName === "TEXTAREA" || e.target.tagName === "INPUT"))) {
      e.preventDefault();
      pttSpaceHeld = false;
      finishVoice(true);
      return;
    }
    if (e.key === "Escape") {
      e.preventDefault();
      finishVoice(false);
      return;
    }
  }
  // Spacebar Push-to-Talk (hold while speaking) when enabled in Input Settings
  // and focus is not on any form/interactive element or modal.
  const isSpace = e.code === "Space" || e.key === " ";
  if (isSpace) {
    if (pttSpaceHeld || voice.ptt) {
      e.preventDefault();
      return;
    }
    if (
      !mod &&
      !e.altKey &&
      !e.shiftKey &&
      !e.isComposing &&
      pushToTalkEnabled() &&
      !isModalOpen() &&
      !isFormOrInteractiveElement(document.activeElement) &&
      !isFormOrInteractiveElement(e.target)
    ) {
      const bot = selectedBot();
      const pod = selectedPod();
      if (bot && pod && !isPodLocked(pod)) {
        e.preventDefault();
        if (e.repeat) return;
        closeComposerMenus();
        if (voice.state === "idle") {
          pttSpaceHeld = true;
          startVoice({ kind: "composer", botId: bot.id }, { ptt: true });
        }
        return;
      }
    }
  }
  if ($("#draw-canvas")) {
    if (mod && e.shiftKey && (e.key === "z" || e.key === "Z")) {
      e.preventDefault();
      drawRedo();
      return;
    }
    if (mod && !e.shiftKey && (e.key === "z" || e.key === "Z")) {
      e.preventDefault();
      drawUndo();
      return;
    }
    if (mod && !e.shiftKey && (e.key === "y" || e.key === "Y")) {
      e.preventDefault();
      drawRedo();
      return;
    }
  }
  if (e.key === "Escape") {
    closeComposerMenus();
    if (state.userMenuOpen) {
      e.preventDefault();
      closeUserMenu();
      return;
    }
    if (isModalOpen()) {
      closeModal();
      return;
    }
    const active = document.activeElement;
    if (active && active !== document.body && active !== document.documentElement && typeof active.blur === "function") {
      e.preventDefault();
      active.blur();
    }
  }
});

window.addEventListener("keyup", (e) => {
  if (e.code === "Space" || e.key === " ") {
    const wasHeld = pttSpaceHeld;
    pttSpaceHeld = false;
    if (wasHeld || voice.ptt) {
      e.preventDefault();
      if (voice.ptt && (voice.state === "recording" || voice.state === "requesting")) {
        finishVoice(true);
      }
    }
  }
});

window.addEventListener("blur", () => {
  if (pttSpaceHeld || pttVolumeHeld || pttMicHeld || voice.ptt) {
    pttSpaceHeld = false;
    pttVolumeHeld = false;
    pttMicHeld = false;
    if (voice.ptt) {
      if (voice.state === "recording") finishVoice(true);
      else if (voice.state === "requesting") finishVoice(false);
    }
  }
});

function togglePod(id) {
  const pod = state.pods.find((p) => p.id === id);
  if (pod && isPodLocked(pod)) {
    state.selectedBotId = null;
    state.selectedLockedPodId = id;
    state.mountedBotId = null;
    renderSidebar();
    renderMain();
    syncWorkspacePane();
    openUnlockPodModal(id);
    return;
  }
  if (state.closedPods.has(id)) state.closedPods.delete(id);
  else state.closedPods.add(id);
  persistClosedPods();
  renderSidebar();
}

function toggleCheckpoint(el) {
  const summary = document.getElementById("cp-" + el.dataset.checkpointId);
  if (!summary) return;
  const hidden = summary.hidden;
  summary.hidden = !hidden;
  el.textContent = (hidden ? "▾" : "▸") + " Compaction checkpoint";
}

function toggleCollapse(el) {
  const c = el.closest(".collapse");
  if (c) c.classList.toggle("open");
}

function copyToClipboard(text) {
  if (navigator.clipboard && navigator.clipboard.writeText) {
    navigator.clipboard
      .writeText(text)
      .then(() => toast("Copied", "ok"))
      .catch(() => toast("Copy failed", "error"));
  } else {
    toast("Copy failed", "error");
  }
}

// ---------------------------------------------------------------------------
// Chat text pinch-to-zoom & scale persistence
// ---------------------------------------------------------------------------

const CHAT_TEXT_SCALE_KEY = "ratchet.chatTextScale";
const CHAT_TEXT_SCALE_MIN = 0.75;
const CHAT_TEXT_SCALE_MAX = 1.65;
let chatTextScale = hydrateChatTextScale();
let chatZoomHudTimer = null;

function hydrateChatTextScale() {
  try {
    const raw = parseFloat(localStorage.getItem(CHAT_TEXT_SCALE_KEY) || "1");
    if (Number.isFinite(raw)) {
      return Math.min(CHAT_TEXT_SCALE_MAX, Math.max(CHAT_TEXT_SCALE_MIN, Math.round(raw * 100) / 100));
    }
  } catch {
    /* ignore storage errors */
  }
  return 1;
}

function ensureChatZoomHud() {
  let el = document.getElementById("chat-zoom-hud");
  if (!el) {
    el = document.createElement("button");
    el.type = "button";
    el.id = "chat-zoom-hud";
    el.className = "chat-zoom-hud";
    el.dataset.action = "chat-zoom-reset";
    el.title = "Reset chat text size to 100%";
    document.body.appendChild(el);
  }
  return el;
}

function showChatZoomHud(scale) {
  const el = ensureChatZoomHud();
  const pct = Math.round(scale * 100);
  el.innerHTML = pct === 100
    ? `<span>Text ${pct}%</span>`
    : `<span>Text ${pct}%</span><span class="hud-reset">Reset</span>`;
  el.classList.add("visible");
  if (chatZoomHudTimer) clearTimeout(chatZoomHudTimer);
  chatZoomHudTimer = setTimeout(() => {
    chatZoomHudTimer = null;
    el.classList.remove("visible");
  }, 1200);
}

function applyChatTextScale(next, opts = {}) {
  let clamped = Math.min(CHAT_TEXT_SCALE_MAX, Math.max(CHAT_TEXT_SCALE_MIN, next));
  if (opts.snap && Math.abs(clamped - 1) < 0.03) clamped = 1;
  clamped = Math.round(clamped * 100) / 100;
  chatTextScale = clamped;
  document.documentElement.style.setProperty("--chat-text-scale", String(clamped));
  const menuVal = document.getElementById("user-menu-zoom-val");
  if (menuVal) menuVal.textContent = `${Math.round(clamped * 100)}%`;
  if (opts.persist) {
    try {
      localStorage.setItem(CHAT_TEXT_SCALE_KEY, String(clamped));
    } catch {
      /* ignore */
    }
  }
  if (opts.showHud) showChatZoomHud(clamped);
}

function setupChatPinchZoom() {
  applyChatTextScale(chatTextScale, { persist: false, showHud: false });
  const appEl = document.getElementById("app");
  if (!appEl) return;

  let active = false;
  let startDist = 0;
  let startScale = 1;
  let pendingScale = null;
  let rafId = 0;

  const isExcludedTarget = (target) => {
    if (!target || typeof target.closest !== "function") return false;
    return Boolean(
      target.closest("#modal-root, .lightbox, .draw-stage, .ws-xterm-stage, canvas.draw-canvas")
    );
  };

  const touchDist = (t1, t2) => Math.hypot(t2.clientX - t1.clientX, t2.clientY - t1.clientY);

  const flush = () => {
    rafId = 0;
    if (pendingScale === null) return;
    const sc = pendingScale;
    pendingScale = null;
    applyChatTextScale(sc, { persist: false, showHud: true, snap: true });
  };

  appEl.addEventListener("touchstart", (e) => {
    if (e.touches.length !== 2) {
      active = false;
      return;
    }
    if (isExcludedTarget(e.target)) return;
    const d = touchDist(e.touches[0], e.touches[1]);
    if (d < 10) return;
    active = true;
    startDist = d;
    startScale = chatTextScale;
    e.preventDefault();
  }, { passive: false });

  appEl.addEventListener("touchmove", (e) => {
    if (!active || e.touches.length !== 2) return;
    e.preventDefault();
    const d = touchDist(e.touches[0], e.touches[1]);
    if (d <= 0 || startDist <= 0) return;
    const ratio = Math.pow(d / startDist, 0.85);
    pendingScale = startScale * ratio;
    if (!rafId) rafId = requestAnimationFrame(flush);
  }, { passive: false });

  const endPinch = (e) => {
    if (!active) return;
    if (e.touches && e.touches.length >= 2) return;
    active = false;
    if (rafId) {
      cancelAnimationFrame(rafId);
      rafId = 0;
    }
    if (pendingScale !== null) {
      const sc = pendingScale;
      pendingScale = null;
      applyChatTextScale(sc, { persist: true, showHud: true, snap: true });
    } else {
      applyChatTextScale(chatTextScale, { persist: true, showHud: true, snap: true });
    }
  };

  appEl.addEventListener("touchend", endPinch, { passive: true });
  appEl.addEventListener("touchcancel", endPinch, { passive: true });
}

function setupMobileSidebarGestures() {
  const sidebar = document.getElementById("sidebar");
  const backdrop = document.getElementById("sidebar-backdrop");
  const tvDock = document.getElementById("avatar-tv-dock");

  if (backdrop) {
    backdrop.addEventListener("click", () => {
      if (isMobileDrawerViewport() && !sidebarCollapsed()) {
        setSidebarCollapsed(true);
      }
    });
  }

  // Android Back gesture / browser Back button unwinds one mobile layer at a
  // time (drawer -> Files/Terminal -> Chat) and only exits from the Chat log.
  window.addEventListener("popstate", () => {
    if (ignoringBackPops > 0) {
      ignoringBackPops -= 1;
      if (ignoringBackPops === 0 && pendingBackRestoreHash) {
        const targetHash = pendingBackRestoreHash;
        pendingBackRestoreHash = "";
        if (location.hash !== targetHash) {
          try {
            history.replaceState(null, "", targetHash);
          } catch {
            /* ignore */
          }
        }
      }
      return;
    }
    const top = mobileBackStack.pop();
    if (top === "modal") {
      if (isModalOpen()) {
        closeModal({ fromPopstate: true });
      }
    } else if (top === "user-menu") {
      closeUserMenu({ fromPopstate: true });
    } else if (top === "pane-menu") {
      closePaneMenu({ fromPopstate: true });
    } else if (top === "composer-menu") {
      closeComposerMenus({ fromPopstate: true });
    } else if (top === "drawer") {
      if (!sidebarCollapsed()) {
        setSidebarCollapsed(true, { fromPopstate: true });
      }
    } else if (top === "ws") {
      if (state.mobileActivePane === "files") {
        if (!stepBackInMobileFiles()) {
          // Already at root; fall through to Chat.
          popMobileBackPredicate((k) => k === "pane" || k === "ws", true);
          setMobileActivePane("chat", { fromPopstate: true });
        }
      }
    } else if (top === "pane") {
      if (state.mobileActivePane !== "chat") {
        setMobileActivePane("chat", { fromPopstate: true });
      }
    }
  });

  if (!sidebar) return;

  let tracking = false;
  let swiping = false;
  let startX = 0;
  let startY = 0;
  let startTime = 0;
  let lastDx = 0;
  let drawerWidth = 288;

  const resetSwipeStyles = () => {
    sidebar.classList.remove("is-swiping");
    sidebar.style.transform = "";
    if (backdrop) {
      backdrop.classList.remove("is-swiping");
      backdrop.style.opacity = "";
    }
  };

  const onTouchStart = (e) => {
    if (!isMobileDrawerViewport() || sidebarCollapsed()) return;
    if (e.touches.length !== 1) {
      if (swiping) resetSwipeStyles();
      tracking = false;
      swiping = false;
      return;
    }
    tracking = true;
    swiping = false;
    startX = e.touches[0].clientX;
    startY = e.touches[0].clientY;
    startTime = Date.now();
    lastDx = 0;
    drawerWidth = Math.max(180, sidebar.getBoundingClientRect().width || 288);
  };

  const onTouchMove = (e) => {
    if (!tracking || e.touches.length !== 1) return;
    const dx = e.touches[0].clientX - startX;
    const dy = e.touches[0].clientY - startY;
    if (!swiping) {
      if (Math.abs(dy) > 12 && Math.abs(dy) >= Math.abs(dx)) {
        // User is scrolling the sidebar vertically.
        tracking = false;
        return;
      }
      if (dx < -10 && Math.abs(dx) > Math.abs(dy) * 1.15) {
        swiping = true;
        sidebar.classList.add("is-swiping");
        if (backdrop) backdrop.classList.add("is-swiping");
      } else {
        return;
      }
    }
    e.preventDefault();
    lastDx = Math.min(0, dx);
    sidebar.style.transform = `translateX(${lastDx}px)`;
    if (backdrop) {
      const progress = Math.max(0, Math.min(1, 1 + lastDx / drawerWidth));
      backdrop.style.opacity = String(progress);
    }
  };

  const onTouchEnd = () => {
    if (!tracking) return;
    tracking = false;
    if (!swiping) return;
    swiping = false;
    const elapsed = Math.max(1, Date.now() - startTime);
    const velocity = -lastDx / elapsed; // px/ms leftward
    resetSwipeStyles();
    if (-lastDx >= Math.min(84, drawerWidth * 0.25) || velocity >= 0.35) {
      setSidebarCollapsed(true);
    }
  };

  for (const el of [sidebar, backdrop, tvDock]) {
    if (!el) continue;
    el.addEventListener("touchstart", onTouchStart, { passive: true });
    el.addEventListener("touchmove", onTouchMove, { passive: false });
    el.addEventListener("touchend", onTouchEnd, { passive: true });
    el.addEventListener("touchcancel", onTouchEnd, { passive: true });
  }
}

// ---------------------------------------------------------------------------
// Boot
// ---------------------------------------------------------------------------

async function init() {
  // Register the minimal pass-through service worker so Chrome satisfies TWA /
  // PWA installability. Failures are harmless (the app works without it).
  if ("serviceWorker" in navigator) {
    navigator.serviceWorker.register("/sw.js").catch(() => {});
  }

  // On phones, start with the sidebar collapsed when no preference exists so
  // the conversation opens directly to the content (☰ reveals the drawer).
  if (window.innerWidth <= 640 && storageGet("ratchet.sidebar") === null) {
    storageSet("ratchet.sidebar", "collapsed");
  }
  setSidebarCollapsed(sidebarCollapsed(), { skipHistory: true });
  state.workspaceView = workspaceViewInitial();
  state.workspacePrimaryPane = workspacePrimaryPaneInitial(state.workspaceView);
  state.workspaceSplitOrientation = workspaceSplitOrientationInitial();
  state.workspaceSplitRatio = workspaceSplitRatioInitial();
  state.workspaceSplitPx = workspaceSplitPxInitial();
  state.workspaceTreePx = workspaceTreePxInitial();
  lastWorkspaceBreakpoint = workspaceBreakpoint();
  lastWorkspaceLayoutKey = workspaceResponsiveLayoutKey();
  state.mobileActivePane = "chat";
  mountAvatarTV();
  setupChatPinchZoom();
  setupMobileSidebarGestures();
  setupTwaPttBridge();
  setupMicHoldToTalk();
  window.addEventListener("resize", syncResponsiveWorkspaceMode);
  let lastMobileViewportH = window.innerHeight;
  let mobileKeyboardWasOpen = false;
  const onViewportResizeForComposer = () => {
    const h = window.visualViewport ? window.visualViewport.height : window.innerHeight;
    const ta = $("#composer-input");
    if (isMobileDrawerViewport() && ta && document.activeElement === ta) {
      if (lastMobileViewportH - h >= 120) {
        mobileKeyboardWasOpen = true;
      } else if (mobileKeyboardWasOpen && h - lastMobileViewportH >= 120) {
        // Android soft keyboard was dismissed (e.g. via Back / keyboard down arrow)
        // while the textarea still held DOM focus: blur so row controls & Send return.
        mobileKeyboardWasOpen = false;
        ta.blur();
      }
    } else {
      mobileKeyboardWasOpen = false;
    }
    lastMobileViewportH = h;
    if (ta) autosize(ta);
  };
  window.addEventListener("resize", onViewportResizeForComposer);
  if (window.visualViewport) {
    window.visualViewport.addEventListener("resize", onViewportResizeForComposer);
  }
  setupWorkspaceResizer();
  setupWorkspaceInnerResizer();
  setupWorkspaceTreeResizer();
  wireWorkspaceDragDrop();
  wireSidebarReorder();
  configureMarkdown();
  configureMermaid();
  initPrimaryAudioCoordinator();

  // Clear unread for the selected bot when the tab becomes visible again,
  // proactively refresh stale state after backgrounding (e.g. Android TWA wake),
  // and report focused-tab presence so the server can suppress duplicate pushes.
  let lastHiddenAt = 0;
  document.addEventListener("visibilitychange", () => {
    if (!document.hidden) {
      const hiddenMs = lastHiddenAt > 0 ? Date.now() - lastHiddenAt : 0;
      lastHiddenAt = 0;
      syncAutoLockWarnings();
      if (state.selectedBotId) {
        const pod = selectedPod();
        if (pod && !isPodLocked(pod)) markBotRead(state.selectedBotId);
      }
      const sseStale =
        state.sse !== "open" ||
        !sseSource ||
        sseSource.readyState === EventSource.CLOSED ||
        (sseLastActivityAt > 0 && Date.now() - sseLastActivityAt > SSE_STALE_TIMEOUT_MS);
      if (hiddenMs >= 2000) {
        pruneStaleTtsQueue({ dropAllAuto: true });
      }
      if (sseStale) {
        pruneStaleTtsQueue({ dropAllAuto: true });
        closeSSESource();
        state.sse = "closed";
        renderHeader();
        syncLatestPill();
        showDisconnectModalSoon(false);
        void attemptSSEReconnect({ resetBackoff: true });
      } else if (hiddenMs >= 2000) {
        syncOnResume();
      }
      // When the tab comes back into view while any bot still shows a busy
      // state, reconcile against the server's ground truth (throttled) so a
      // missed bot_state: sleeping can never survive a background/foreground
      // cycle.
      if (anyBotBusy()) {
        reconcileBotStates();
      }
    } else {
      lastHiddenAt = Date.now();
      if (pttVolumeHeld || pttMicHeld) {
        pttVolumeHeld = false;
        pttMicHeld = false;
        if (voice.ptt && (voice.state === "recording" || voice.state === "requesting")) {
          finishVoice(voice.state === "recording");
        }
      }
    }
    syncTwaPttArm();
    sendPresence();
  });
  window.addEventListener("focus", () => sendPresence());
  window.addEventListener("blur", () => sendPresence());
  // Repeat notification taps inside an already-open TWA navigate to
  // #/bot/<id>; switch the active bot live without a full reload.
  window.addEventListener("hashchange", () => {
    if (ignoringBackPops > 0) return;
    const id = deepLinkBotIdFromHash();
    if (!id) return;
    const pod = findPodForBot(id);
    if (pod && !isPodLocked(pod)) {
      if (state.selectedBotId !== id) {
        selectBot(id);
      } else {
        scrollToLatest();
        markBotRead(id);
      }
      closeModal();
      closeUserMenu();
      closePaneMenu();
      closeComposerMenus();
      if (isMobileDrawerViewport() && !sidebarCollapsed()) {
        setSidebarCollapsed(true);
      }
      if (state.mobileActivePane !== "chat") {
        setMobileActivePane("chat");
      }
      syncOnResume();
      return;
    }
    const lockedPods = state.pods.filter((p) => isPodLocked(p));
    if (lockedPods.length > 0) {
      state.selectedBotId = null;
      state.selectedLockedPodId = lockedPods[0].id;
      state.mountedBotId = null;
      persistSelectedBot();
      renderSidebar();
      renderMain();
      toast("That bot lives in a locked encrypted Pod — unlock it to open it", "warn");
    } else {
      toast(`Bot "${id}" not found`, "warn");
    }
  });
  setInterval(() => {
    if (!document.hidden) syncAutoLockWarnings();
  }, 5000);

  // Unlock & warm the shared TTS AudioContext on standard browser user-activation
  // events (separate from the microphone ctx so stopVoiceStreams() never kills
  // TTS playback). Unlocking unconditionally on the user's first click/tap/key
  // guarantees foreground and background SSE turn summaries play automatically.
  const ttsUnlockOnGesture = () => {
    if (!ttsPlayer.ctx || ttsPlayer.ctx.state !== "running" || !ttsPlayer.warmed) {
      unlockTtsAudioContext();
    }
  };
  document.addEventListener("click", ttsUnlockOnGesture, { passive: true });
  document.addEventListener("pointerup", ttsUnlockOnGesture, { passive: true });
  document.addEventListener("touchend", ttsUnlockOnGesture, { passive: true });
  document.addEventListener("keydown", ttsUnlockOnGesture);
  document.addEventListener("submit", ttsUnlockOnGesture);

  renderAll();
  ensureStateReconciler();
  connectSSE();
  try {
    updateMe(await api("/api/me"));
    renderHeader();
    syncTwaPttArm();
  } catch {
    /* the header degrades gracefully without /api/me */
  }
  await refreshPods();
  if (isAdmin()) await refreshLogs();
  await handleUnlockDeepLink();
  try {
    const params = new URLSearchParams(window.location.search);
    if (params.get("welcome") === "1") {
      params.delete("welcome");
      const qs = params.toString();
      history.replaceState(null, "", window.location.pathname + (qs ? `?${qs}` : "") + window.location.hash);
      void openAccountProfileModal({ welcome: true });
    }
  } catch { /* ignore */ }
}

init();
