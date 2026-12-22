package ui

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestTurnNavJumpsToUserTurnTopsVM verifies that the ↑ / ↓ conversation margin
// arrows step accurately to the top of each user turn (TURN_NAV_TOP_PAD = 14px
// below .thread-scroll's content top) across long histories, rapid consecutive
// clicks, mid-jump DOM rebuilds / layout height shifts (e.g. streaming tokens,
// hydrated images/diagrams, updateTileTimeline), and manual user scroll cancels.
func TestTurnNavJumpsToUserTurnTopsVM(t *testing.T) {
	_, slice := appJSForVM(t)
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for turn-nav VM test")
	}

	code := strings.Join([]string{
		slice("const tileRuntimeState = new WeakMap();", "function disposeMountedTileEl("),
		slice("function isNearBottom(el)", "function scrollForStreamingTurn("),
	}, "\n")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

let nowMs = 1000;
const rafQueue = [];
let rafSeq = 0;
function flushFrames(stepMs = 50, maxSteps = 20) {
  let steps = 0;
  while (rafQueue.length > 0 && steps < maxSteps) {
    steps++;
    nowMs += stepMs;
    const batch = rafQueue.splice(0, rafQueue.length);
    for (const item of batch) {
      if (!item.cancelled) item.fn(nowMs);
    }
  }
}

// Simulated scrollable timeline with arbitrary layout offsets and replaceable DOM nodes.
function makeTurnEl(seq, offsetY, kind = "user") {
  const classes = new Set(["msg", kind]);
  return {
    offsetY,
    isConnected: true,
    dataset: { msgSeq: String(seq), createdAt: "" },
    classList: {
      add: (...cs) => cs.forEach((c) => classes.add(c)),
      remove: (...cs) => cs.forEach((c) => classes.delete(c)),
      contains: (c) => classes.has(c),
    },
    getBoundingClientRect() {
      return { top: scrollRectTop + scrollEl.clientTop + this.offsetY - scrollEl.scrollTop };
    },
  };
}

let scrollRectTop = 84;
let turnEls = [];
const scrollEl = {
  scrollTop: 0,
  clientTop: 0,
  clientHeight: 700,
  scrollHeight: 28000,
  getBoundingClientRect: () => ({ top: scrollRectTop }),
  querySelectorAll: (sel) => {
    if (sel === ".msg.user, .msg.interview-response") return turnEls;
    return [];
  },
  querySelector: (sel) => {
    if (sel === ".thread-locked-screen") return null;
    const m = sel.match(/data-msg-seq="([^"]+)"/);
    if (m) return turnEls.find((e) => e.dataset.msgSeq === m[1]) || null;
    return null;
  },
};

const upBtn = { hidden: true };
const downBtn = { hidden: true };
const hudEl = {
  hidden: true,
  textContent: "",
  dataset: {},
  offsetWidth: 40,
  classList: { add() {}, remove() {} },
};
const latestPill = {
  hidden: true,
  disabled: false,
  textContent: "",
  innerHTML: "",
  dataset: {},
  classList: { add() {}, remove() {} },
};
const stageEl = { classList: { add() {}, remove() {} } };
const tileEl = {
  dataset: { tileId: "L1", botId: "bot-1" },
  classList: { contains: (c) => c === "chat-tile" },
  querySelector: (sel) => {
    if (sel === ".thread-scroll") return scrollEl;
    if (sel === ".turn-nav-btn.up") return upBtn;
    if (sel === ".turn-nav-btn.down") return downBtn;
    if (sel === ".turn-nav-hud") return hudEl;
    if (sel === ".latest-pill") return latestPill;
    if (sel === ".thread-stage") return stageEl;
    return null;
  },
};

const sandbox = {
  WeakMap,
  Set,
  Map,
  Number,
  String,
  Boolean,
  Array,
  Math,
  CSS: { escape: (s) => String(s) },
  Date: { now: () => nowMs },
  performance: { now: () => nowMs },
  window: { matchMedia: () => ({ matches: false }) },
  requestAnimationFrame: (fn) => {
    const id = ++rafSeq;
    rafQueue.push({ id, fn, cancelled: false });
    return id;
  },
  cancelAnimationFrame: (id) => {
    const hit = rafQueue.find((x) => x.id === id);
    if (hit) hit.cancelled = true;
  },
  setTimeout: () => 1,
  clearTimeout: () => {},
  state: { syncingOnResume: false, sse: "open", selectedBotId: "bot-1", threads: new Map() },
  $: () => null,
  $$: () => [tileEl],
  isMultiTileActive: () => false,
  resolveTileEl: () => tileEl,
  getFocusedTileEl: () => tileEl,
  podForTileEl: () => ({ id: "p1", locked: false }),
  botForTileEl: () => ({ id: "bot-1" }),
  selectedBot: () => ({ id: "bot-1" }),
  isPodLocked: () => false,
  bumpTurnNavScrollActive: () => {},
  fmtTurnElapsedAgo: () => "",
  getThread: () => ({ messages: [] }),
};

vm.createContext(sandbox);
vm.runInContext(process.env.SEC_CODE, sandbox);

// 1. Long-distance multi-turn history (28,000px): ↑ jumps to each exact user turn top (offsetY - 14).
turnEls = [
  makeTurnEl(10, 20, "user"),
  makeTurnEl(20, 4200, "user"),
  makeTurnEl(30, 12800, "interview-response"),
  makeTurnEl(40, 23500, "user"),
];
scrollEl.scrollHeight = 28000;
scrollEl.clientHeight = 700;
scrollEl.scrollTop = 27300; // bottom (maxScroll = 27300)

sandbox.jumpUserTurn(-1, tileEl);
flushFrames(60);
assert.equal(scrollEl.scrollTop, 23500 - 14, "first ↑ lands at exact top of turn 4");
assert.equal(hudEl.textContent, "4/4");

sandbox.jumpUserTurn(-1, tileEl);
flushFrames(60);
assert.equal(scrollEl.scrollTop, 12800 - 14, "second ↑ across 10,700px lands at exact top of interview turn 3");
assert.equal(hudEl.textContent, "3/4");

// 2. Rapid consecutive ↑ clicks mid-flight step cleanly to turn 1 without losing place.
sandbox.jumpUserTurn(-1, tileEl);
flushFrames(50, 1); // advance only 1 frame (mid-animation!)
assert.ok(scrollEl.scrollTop > 4200 && scrollEl.scrollTop < 12786, "mid-flight scroll");
sandbox.jumpUserTurn(-1, tileEl); // second click while in flight!
flushFrames(60);
assert.equal(scrollEl.scrollTop, 20 - 14, "rapid second ↑ lands at exact top of turn 1");
assert.equal(upBtn.hidden, true, "at turn 1, ↑ hides");
assert.equal(downBtn.hidden, false, "at turn 1, ↓ shows");

// 3. Mid-jump DOM replacement + layout shift (e.g. image/Mermaid hydration or updateTileTimeline rebuild):
//    turn 2 moves from offsetY=4200 to offsetY=5150 on a brand-new DOM node with same data-msg-seq="20".
sandbox.jumpUserTurn(1, tileEl);
flushFrames(50, 2); // halfway through smooth jump toward turn 2
assert.equal(sandbox.isTurnJumpActive(tileEl), true, "turn jump active mid-animation");
for (const old of turnEls) old.isConnected = false;
turnEls = [
  makeTurnEl(10, 20, "user"),
  makeTurnEl(20, 5150, "user"), // shifted +950px on fresh DOM node!
  makeTurnEl(30, 13750, "interview-response"),
  makeTurnEl(40, 24450, "user"),
];
scrollEl.scrollHeight = 28950;
flushFrames(60);
assert.equal(scrollEl.scrollTop, 5150 - 14, "re-anchored by data-msg-seq onto shifted fresh DOM node!");
assert.equal(sandbox.isTurnJumpActive(tileEl), false);

// 4. Stepping ↓ through remaining turns and then one final ↓ to thread bottom.
sandbox.jumpUserTurn(1, tileEl);
flushFrames(60);
assert.equal(scrollEl.scrollTop, 13750 - 14, "↓ lands on turn 3");

sandbox.jumpUserTurn(1, tileEl);
flushFrames(60);
assert.equal(scrollEl.scrollTop, 24450 - 14, "↓ lands on turn 4");

sandbox.jumpUserTurn(1, tileEl);
flushFrames(60);
assert.equal(scrollEl.scrollTop, 28950 - 700, "final ↓ after last user turn lands at maxScroll");
assert.equal(downBtn.hidden, true, "at bottom, ↓ hides");

// 5. Manual user wheel/touch cancels an active jump in place without snapping further.
sandbox.jumpUserTurn(-1, tileEl);
flushFrames(50, 2);
const stoppedAt = scrollEl.scrollTop;
assert.ok(stoppedAt < 28250 && stoppedAt > 24436);
sandbox.clearTurnJumpPending(tileEl);
flushFrames(60);
assert.equal(scrollEl.scrollTop, stoppedAt, "manual scroll interruption stops animation immediately");

console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("turn-nav VM test failed: %v\n%s", err, out)
	}
	if !strings.HasSuffix(strings.TrimSpace(string(out)), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
