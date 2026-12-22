package ui

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestTaskRatchetAvatarMatchesParent verifies that when a bot using the
// "ratchet" avatar performs a child task (selected task thread, renamed/auto-
// titled task, live TTS speech, audition, or TWA native speech), the TV renders
// the exact same ratchet look (theme/colors/morph/chest) and the exact same
// nameplate title beneath the ratchet avatar as the parent bot's normal one —
// never falling back to an unconfigured default ratchet and never changing the
// nameplate title beneath the ratchet avatar to the task's title.
func TestTaskRatchetAvatarMatchesParent(t *testing.T) {
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for task ratchet avatar VM test")
	}

	appJS, slice := appJSForVM(t)
	_ = appJS

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"type":"module"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	sub, err := fs.Sub(distFS, "dist")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := fs.ReadDir(sub, ".")
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".js") {
			continue
		}
		data, err := fs.ReadFile(sub, ent.Name())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ent.Name()), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	appCode := strings.Join([]string{
		slice("function activePodBots(pod)", "function getStream(botId)"),
		slice("function allBots()", "let contextMenu = null;"),
		slice("let avatarTvPopped = false;", "function mountAvatarTV()"),
		slice("function enqueueTtsCue(bot, payload)", "function purgeSpeechHistoryForPod(podId)"),
		slice("function playTtsCustomText(text, voice, opts = {})", "function playTtsPreview("),
		slice("let twaMessagePort = null;", "function syncTwaPttArm()"),
		slice("function handleTtsSpeakEvent(ev)", "function handleMessageCreated(ev)"),
	}, "\n")

	scriptPath := filepath.Join(dir, "test.mjs")
	script := `
import assert from "node:assert/strict";
import vm from "node:vm";

// Minimal DOM + 2D canvas harness so the real avatarTV mounts, runs syncMeta,
// resolves the ratchet palette + nameplate title, and paints via Canvas2DFallbackRenderer.
const paintedFrames = [];
function makeEl(tag = "div") {
  const classes = new Set();
  const children = [];
  const attrs = new Map();
  const el = {
    tagName: tag.toUpperCase(),
    hidden: false,
    disabled: false,
    textContent: "",
    title: "",
    dataset: {},
    style: { setProperty() {}, removeProperty() {} },
    width: 320,
    height: 320,
    classList: {
      add: (...cs) => cs.forEach((c) => classes.add(c)),
      remove: (...cs) => cs.forEach((c) => classes.delete(c)),
      toggle: (c, force) => {
        const on = force === undefined ? !classes.has(c) : Boolean(force);
        if (on) classes.add(c); else classes.delete(c);
        return on;
      },
      contains: (c) => classes.has(c),
    },
    setAttribute: (k, v) => attrs.set(k, String(v)),
    getAttribute: (k) => (attrs.has(k) ? attrs.get(k) : null),
    removeAttribute: (k) => attrs.delete(k),
    addEventListener() {},
    removeEventListener() {},
    appendChild: (ch) => { children.push(ch); return ch; },
    getBoundingClientRect: () => ({ left: 0, top: 0, width: 280, height: 280 }),
  };
  if (tag === "canvas") {
    el.getContext = (kind) => {
      if (kind !== "2d") return null; // force deterministic 2D fallback renderer
      const ops = { strokes: [], fills: [], texts: [] };
      const ctx2d = {
        fillStyle: "",
        strokeStyle: "",
        lineWidth: 1,
        font: "",
        textAlign: "",
        textBaseline: "",
        fillRect(x, y, w, h) {
          ops.fills.push({ style: this.fillStyle, x, y, w, h });
        },
        clearRect() {},
        save() {},
        restore() {},
        beginPath() {},
        closePath() {},
        arc() {},
        moveTo() {},
        lineTo() {},
        stroke() {
          ops.strokes.push(this.strokeStyle);
        },
        fillText(text) {
          ops.texts.push({ text, color: this.fillStyle });
          paintedFrames.push({
            title: text,
            accentHex: this.fillStyle,
            primaryHex: ops.strokes[ops.strokes.length - 1] || "",
          });
        },
      };
      return ctx2d;
    };
  }
  return el;
}

function makeContainer() {
  const bySelector = new Map();
  for (const sel of [
    ".avatar-tv",
    ".avatar-tv-screen",
    ".avatar-tv-name",
    ".avatar-tv-bar",
    ".avatar-tv-stop",
    ".avatar-tv-live",
    ".avatar-tv-queue",
    ".avatar-tv-caption-shell",
    ".avatar-tv-caption",
    ".avatar-tv-caption-text",
    ".avatar-tv-caption-resizer",
  ]) {
    bySelector.set(sel, makeEl("div"));
  }
  const c = makeEl("div");
  let html = "";
  Object.defineProperty(c, "innerHTML", {
    get: () => html,
    set: (v) => { html = v; },
  });
  c.querySelector = (sel) => bySelector.get(sel) || null;
  c._els = bySelector;
  return c;
}

globalThis.window = globalThis;
globalThis.addEventListener = () => {};
globalThis.removeEventListener = () => {};
globalThis.matchMedia = () => ({ matches: false, addEventListener() {}, removeEventListener() {} });
globalThis.localStorage = { getItem: () => null, setItem() {}, removeItem() {} };
globalThis.document = {
  hidden: false,
  body: makeEl("body"),
  createElement: (tag) => makeEl(tag),
  createTextNode: (t) => ({ textContent: t }),
  querySelector: () => null,
  querySelectorAll: () => [],
  addEventListener() {},
};
globalThis.performance = { now: () => 1000 };
globalThis.requestAnimationFrame = () => 1;
globalThis.cancelAnimationFrame = () => {};

const avatarMod = await import("./avatar.js");
const { avatarTV, resolveBotChannel, normalizeAvatarHead, resolveRatchetPalette, normalizeRatchetConfig } = avatarMod;

const container = makeContainer();
avatarTV.mount(container);

const syncCalls = [];
const origSyncMeta = avatarTV.syncMeta.bind(avatarTV);
avatarTV.syncMeta = (meta) => {
  syncCalls.push(meta);
  return origSyncMeta(meta);
};

const parentConfig = JSON.stringify({
  ratchetTheme: "amber",
  headShape: "dome",
  torsoShape: "heavy",
  chestStyle: "icon",
  chestIcon: "git",
});
const expectedPalette = resolveRatchetPalette(normalizeRatchetConfig(parentConfig));

const task1 = {
  id: "task-1",
  pod_id: "pod-1",
  kind: "task",
  parent_bot_id: "bot-1",
  name: "builder--t1",
  task_seq: 1,
  task_status: "open",
  task_title: "Fix flaky CI pipeline",
  task_description: "Investigate timeout in integration suite",
  state: "running_tool",
  current_activity: "Running go test",
  // Task DB/API rows carry no avatar or TTS fields of their own.
};
const bot1 = {
  id: "bot-1",
  pod_id: "pod-1",
  kind: "bot",
  name: "builder",
  display_name: "Builder",
  avatar_head: "ratchet",
  avatar_config: parentConfig,
  tts_enabled: true,
  tts_voice: "caramel-2-female",
  state: "sleeping",
  tasks: [task1],
};
const bot2 = {
  id: "bot-2",
  pod_id: "pod-1",
  kind: "bot",
  name: "reviewer",
  display_name: "Reviewer",
  avatar_head: "ratchet",
  avatar_config: JSON.stringify({ ratchetTheme: "cyan" }),
  tts_enabled: true,
  state: "sleeping",
  tasks: [],
};
const pod1 = { id: "pod-1", slug: "main", bots: [bot1, bot2] };

const ttsAutoSpokenSet = new Set();
const sandbox = {
  window: { avatarTV },
  document: globalThis.document,
  Date,
  Set,
  Map,
  Number,
  String,
  Boolean,
  Array,
  Math,
  JSON,
  setTimeout,
  clearTimeout,
  resolveBotChannel,
  normalizeAvatarHead,
  sidebarCollapsed: () => false,
  isPodLocked: (p) => Boolean(p && p.locked),
  ssePodLocked: () => false,
  ttsServerEnabled: () => true,
  isMultiTileActive: () => false,
  isPrimaryAudioTab: () => true,
  claimPrimaryAudioTab: () => {},
  stopTtsPlayback: () => {
    sandbox.ttsPlayer.queue = [];
    sandbox.ttsPlayer.current = null;
    sandbox.ttsPlayer.speaking = false;
  },
  unlockTtsAudioContext: () => {},
  ttsPump: () => {},
  ensureSpeechHistoryLoaded: () => {},
  recordLiveSpeechEvent: () => {},
  stripSpeechPauseTags: (s) => String(s || "").replace(/<p:\d+>/g, "").trim(),
  isTtsEventStale: () => false,
  isActivelyPumpingLiveTts: () => false,
  parseTtsPayloadTs: () => Date.now(),
  createSpeechTimeline: (text, id) => ({ utteranceId: id, words: [], wordTexts: String(text || "").split(/\s+/).filter(Boolean), totalWeight: 1 }),
  updateTtsSpeakingPill: () => sandbox.syncAvatarTVMeta(),
  getSpeechBucket: () => ({ events: [] }),
  speechEntryKey: (e) => String(e.id),
  toast: (m) => { throw new Error("unexpected toast: " + m); },
  audioChannel: null,
  sseRestoring: false,
  ttsAutoSpokenSet,
  rememberTtsSpoken: (k) => ttsAutoSpokenSet.add(k),
  ttsPlayer: {
    ctx: { state: "running" },
    speaking: false,
    nativeSpeaking: false,
    current: null,
    currentLabel: "",
    currentSummary: "",
    queue: [],
  },
  state: {
    sse: "open",
    syncingOnResume: false,
    selectedBotId: "bot-1",
    selectedLockedPodId: "",
    previewAvatarHead: "",
    previewAvatarConfig: "",
    pods: [pod1],
    threads: new Map(),
    botStates: new Map(),
    speechHistory: new Map(),
    lastInterruptedCaptionByBot: new Map(),
  },
};

vm.createContext(sandbox);
vm.runInContext(process.env.APP_CODE, sandbox);

// 1. Capture the parent bot's normal ratchet avatar & nameplate title.
paintedFrames.length = 0;
syncCalls.length = 0;
sandbox.state.selectedBotId = "bot-1";
sandbox.syncAvatarTVMeta();
const normalMeta = syncCalls[syncCalls.length - 1];
const normalPaint = paintedFrames[paintedFrames.length - 1];
assert.equal(normalMeta.headId, "ratchet");
assert.equal(normalMeta.avatarConfig, parentConfig);
assert.equal(normalMeta.titleText, "Builder");
assert.ok(normalPaint, "normal bot painted");
assert.equal(normalPaint.title, "BUILDER");
assert.equal(normalPaint.accentHex, expectedPalette.accentHex);
assert.equal(normalPaint.primaryHex, expectedPalette.primaryHex);

// 2. Select the active child task: look AND nameplate title must be identical to normal bot.
syncCalls.length = 0;
sandbox.state.selectedBotId = "task-1";
sandbox.syncAvatarTVMeta();
const taskMeta = syncCalls[syncCalls.length - 1];
const taskPaint = paintedFrames[paintedFrames.length - 1];
assert.equal(taskMeta.headId, normalMeta.headId, "task uses parent avatar head");
assert.equal(taskMeta.avatarConfig, normalMeta.avatarConfig, "task uses parent avatar_config instead of default classic");
assert.equal(taskMeta.titleText, "Builder", "task passes parent titleText, not task_title");
assert.equal(taskMeta.botBusy, true, "active task drives busy animation");
assert.deepEqual(taskPaint, normalPaint, "rendered ratchet palette and nameplate title match normal bot identically");

// 3. Renaming or clearing the task title never changes the title beneath the ratchet avatar.
task1.task_title = "Deploy staging cluster";
sandbox.syncAvatarTVMeta();
assert.equal(syncCalls[syncCalls.length - 1].titleText, "Builder");
assert.equal(paintedFrames[paintedFrames.length - 1].title, "BUILDER");

task1.task_title = ""; // falls back to "Task #1" in sidebar/header
assert.equal(sandbox.botLabel(task1), "Task #1");
sandbox.syncAvatarTVMeta();
assert.equal(syncCalls[syncCalls.length - 1].titleText, "Builder");
assert.equal(paintedFrames[paintedFrames.length - 1].title, "BUILDER");

// 4. Explicit avatar_config.title on parent is preserved identically on both parent and task.
const customTitleCfg = JSON.stringify({ ...JSON.parse(parentConfig), title: "RATCHET-9" });
bot1.avatar_config = customTitleCfg;
sandbox.state.selectedBotId = "bot-1";
sandbox.syncAvatarTVMeta();
const parentCustomPaint = paintedFrames[paintedFrames.length - 1];
assert.equal(parentCustomPaint.title, "RATCHET-9");

sandbox.state.selectedBotId = "task-1";
sandbox.syncAvatarTVMeta();
assert.equal(paintedFrames[paintedFrames.length - 1].title, "RATCHET-9");
assert.deepEqual(paintedFrames[paintedFrames.length - 1], parentCustomPaint);
bot1.avatar_config = parentConfig;

// 5. Parent bot with slug name only (empty display_name): task still matches parent ("BUILDER").
bot1.display_name = "";
task1.task_title = "Audit dependencies";
sandbox.state.selectedBotId = "bot-1";
sandbox.syncAvatarTVMeta();
const slugParentPaint = paintedFrames[paintedFrames.length - 1];
assert.equal(slugParentPaint.title, "BUILDER");

sandbox.state.selectedBotId = "task-1";
sandbox.syncAvatarTVMeta();
assert.deepEqual(paintedFrames[paintedFrames.length - 1], slugParentPaint);
bot1.display_name = "Builder";

// 6. Live TTS speech from the child task (even while another bot is selected)
// inherits parent tts_enabled/tts_voice, parent avatar_config, and parent ratchet title.
sandbox.state.selectedBotId = "bot-2";
sandbox.syncAvatarTVMeta();
assert.equal(paintedFrames[paintedFrames.length - 1].title, "REVIEWER");

sandbox.handleTtsSpeakEvent({
  bot_id: "task-1",
  pod_id: "pod-1",
  payload: { id: 101, seq: 3, phase: "final", text: "Finished running tests." },
});
assert.equal(sandbox.ttsPlayer.queue.length, 1, "task speech enqueued using parent tts_enabled");
const queued = sandbox.ttsPlayer.queue[0];
assert.equal(queued.voice, "caramel-2-female");
assert.equal(queued.headId, "ratchet");
assert.equal(queued.avatarConfig, parentConfig);
assert.equal(queued.titleText, "Builder");

// Simulate active playback of the task's queued TTS cue.
sandbox.ttsPlayer.speaking = true;
sandbox.ttsPlayer.current = queued;
sandbox.syncAvatarTVMeta();
const speakingMeta = syncCalls[syncCalls.length - 1];
const speakingPaint = paintedFrames[paintedFrames.length - 1];
assert.equal(speakingMeta.headId, "ratchet");
assert.equal(speakingMeta.avatarConfig, parentConfig);
assert.equal(speakingMeta.titleText, "Builder");
assert.equal(speakingPaint.title, "BUILDER");
assert.equal(speakingPaint.accentHex, expectedPalette.accentHex);

// 7. Auditioning a task speech entry & Android TWA native TTS state also preserve parent ratchet look & title.
sandbox.ttsPlayer.speaking = false;
sandbox.ttsPlayer.current = null;
sandbox.auditionSpeechEntry(task1, { id: 102, seq: 4, text: "Audition check" }, "id:102");
assert.equal(sandbox.ttsPlayer.queue.length, 1);
assert.equal(sandbox.ttsPlayer.queue[0].avatarConfig, parentConfig);
assert.equal(sandbox.ttsPlayer.queue[0].titleText, "Builder");
assert.equal(sandbox.ttsPlayer.queue[0].voice, "caramel-2-female");

sandbox.handleTwaNativeTtsState({ speaking: true, botId: "task-1", text: "Native speech" });
assert.equal(sandbox.ttsPlayer.speaking, true);
assert.equal(sandbox.ttsPlayer.current.avatarConfig, parentConfig);
assert.equal(sandbox.ttsPlayer.current.titleText, "Builder");
assert.equal(paintedFrames[paintedFrames.length - 1].title, "BUILDER");
sandbox.handleTwaNativeTtsState({ speaking: false, botId: "task-1" });

// 8. Empty explicit meta.titleText ("") in avatarTV.syncMeta does NOT leak meta.label onto the ratchet nameplate.
avatarTV.syncMeta({
  speaking: false,
  collapsed: false,
  popped: false,
  botId: "orphan-task",
  label: "Should Not Appear",
  titleText: "",
  headId: "ratchet",
  avatarConfig: parentConfig,
});
assert.equal(paintedFrames[paintedFrames.length - 1].title, "RATCHET");

console.log("ok");
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(nodeBin, scriptPath)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "APP_CODE="+appCode)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("task ratchet avatar VM test failed: %v\n%s", err, out)
	}
	if !strings.HasSuffix(strings.TrimSpace(string(out)), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
