// What the page shows of a Pod whose sandbox does not answer. Run by `go test ./internal/ui`.
import { test } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import vm from "node:vm";
import { quotaCapText } from "./podlimits.js";

const app = fs.readFileSync(new URL("./app.js", import.meta.url), "utf8");
const slice = (from, to) => app.slice(app.indexOf(from), app.indexOf(to, app.indexOf(from)));
const code = [
  slice("function isPodLocked(pod)", "// Fully scrub"),
  slice("function vmPill(vm, pod)", "const SPEAKER_ON_SVG"),
  slice("// withoutProcesses is", "function openPodTopModal("),
  slice("// takeVMStatus makes", "function handleCheckpointCreated("),
  slice("function isPodPreviewPodSleeping(", "function parsePodPreviewZoom("),
].join("\n");

const esc = vm.runInNewContext(`${slice("const ESC_MAP = ", "function num(")}; esc`);

// element is one with the innerHTML of a browser, which has quotes in a text as they are.
function element() {
  let html = "";
  const unquoted = (text) => text.replace(/&quot;/g, '"').replace(/&#39;|&#x27;/g, "'");
  return {
    get innerHTML() { return html; },
    set innerHTML(to) { html = to.replace(/(^|>)[^<]+/g, unquoted); },
    get textContent() { return unquoted(html.replace(/<[^>]*>/g, "")).replace(/&lt;/g, "<").replace(/&gt;/g, ">").replace(/&amp;/g, "&"); },
  };
}

function page(pods = [], more = "") {
  const p = { state: { pods }, timers: [], told: [], list: [], setTimeout: (f) => p.timers.push(f), api: async () => p.list, esc, escAttr: esc, fmtRelativeUntil: String, fmtCPU: String, fmtBytes: String };
  for (const name of ["RUNNING", "IDLE", "LOCKED", "UNLOCKED"]) p[`POD_${name}_EMOJI`] = name;
  p.handlePodVMStatus = (ev) => {
    p.told.push(ev);
    p.takeVMStatus(p.state.pods.find((x) => x.id === ev.pod_id), ev.payload);
  };
  vm.runInNewContext(more || code, p);
  return p;
}
const UNKNOWN = { state: "unknown", error: "the sandbox did not answer in time" };

test("without an answer of the sandbox, a Pod stays as it was last known", () => {
  const pod = { id: "p", vm_status: { state: "active", tmux_active: true, cpu_percent: 5 } };
  const p = page([pod]);
  p.takeVMStatus(pod, UNKNOWN);
  assert.equal(pod.vm_status.state, "active");
  assert.match(p.vmPill(pod.vm_status, pod), /RUNNING/);
  assert.match(p.vmPill(pod.vm_status, pod), /last known/);
  assert.match(p.podTerminalButton(pod), /terminal: running/);
  p.takeVMStatus(pod, UNKNOWN);
  assert.equal(pod.vm_status.tmux_active, true, "the second time too");
  assert.equal(p.timers.length, 1);
  p.takeVMStatus(pod, { state: "active" });
  assert.doesNotMatch(p.vmPill(pod.vm_status, pod), /last known/);
});

test("the lock is not from the sandbox, and counts", () => {
  const pod = { id: "p", encrypted: true, vm_status: { state: "active", encrypted: true, unlocked_until: "1" } };
  const p = page([pod]);
  p.takeVMStatus(pod, { ...UNKNOWN, encrypted: true, unlocked_until: "2" });
  assert.equal(pod.vm_status.unlocked_until, "2");
  p.takeVMStatus(pod, { state: "locked", encrypted: true, locked: true });
  assert.equal(p.isPodLocked(pod), true);
  p.takeVMStatus(pod, { ...UNKNOWN, encrypted: true, locked: false });
  assert.equal(p.isPodLocked(pod), false);
  assert.equal(pod.vm_status.state, "unknown", "it is not running because it was locked");
});

test("a Pod of which nothing is known is not shown as stopped", () => {
  const pod = { id: "p" };
  const p = page([pod]);
  p.takeVMStatus(pod, UNKNOWN);
  assert.match(p.vmPill(pod.vm_status, pod), /does not answer/);
  assert.match(p.podTerminalButton(pod), /not known whether it runs/);
  assert.equal(p.vmPill({ state: "reaped" }, pod), "");
});

test("everything that shows a kept state says that it is old", () => {
  const p = page();
  for (const [vm_status, icon] of [[{ state: "active", tmux_active: true }, /RUNNING/], [{ state: "idle_grace" }, /IDLE/], [{ state: "reaped" }, /Stopped when last known: the sandbox does not answer/]]) {
    const pod = { id: "p", vm_status };
    const shown = () => [p.vmPill(pod.vm_status, pod), p.podTerminalButton(pod), p.renderPodTopGauges(pod.vm_status)];
    for (const html of shown()) assert.doesNotMatch(html, /last known/);
    p.takeVMStatus(pod, UNKNOWN);
    for (const html of shown()) assert.match(html, /last known/);
    assert.match(shown()[0], icon);
    assert.match(shown()[1], vm_status.tmux_active ? /aria-label="Open Pod terminal \(running, last known\)"/ : /not running \(last known: the sandbox does not answer\)/);
    assert.match(p.terminalDot(pod.vm_status), /stale.*last known/);
    p.takeVMStatus(pod, vm_status);
    for (const html of shown()) assert.doesNotMatch(html, /last known/);
  }
  assert.match(quotaCapText({ vm_status: { quota_cpu_cap: 2, stale: true } }, "cpu"), /last known/);
  assert.doesNotMatch(quotaCapText({ vm_status: { quota_cpu_cap: 2 } }, "cpu"), /last known/);
});

test("a preview says asleep only of a Pod that is known to be", () => {
  const pod = { id: "p", vm_status: { state: "reaped" } };
  const p = page([pod]);
  assert.equal(p.isPodPreviewPodSleeping(pod), true);
  p.takeVMStatus(pod, UNKNOWN);
  assert.equal(p.isPodPreviewPodSleeping(pod), false);
  assert.equal(p.isPodPreviewPodSleeping({ vm_status: UNKNOWN }), false);
});

test("the page asks again until the sandbox answers", async () => {
  const pods = ["a", "b"].map((id) => ({ id, vm_status: { state: "active" } }));
  const p = page(pods);
  for (const pod of pods) p.takeVMStatus(pod, UNKNOWN);
  p.list = [{ id: "a", vm_status: { state: "reaped" } }, { id: "b", vm_status: UNKNOWN }, { id: "new", vm_status: { state: "active" } }];
  await p.timers[0]();
  assert.deepEqual(p.told.map((ev) => ev.pod_id), ["a"]);
  assert.equal(p.timers.length, 2);
  p.takeVMStatus(pods[1], { state: "idle_grace" }); // an event
  p.list = [{ id: "b", vm_status: { state: "active" } }];
  await p.timers[1]();
  assert.equal(pods[1].vm_status.state, "idle_grace");
  assert.equal(p.timers.length, 2, "nothing left to ask");
});

// open is the page with the header, the live top and the Container tab of a Pod; p.top is what
// the server answers to its request.
function open(status, { live = true, tab = false } = {}) {
  const pod = { id: "p", vm_status: status };
  const p = page([pod], "0");
  const els = {};
  const cells = [];
  for (const id of ["gauges", "live", "note", "tbody"]) els[`#pod-top-${id}`] = element();
  const pane = { dataset: {} };
  const root = { querySelector: (sel) => (tab && (!sel.includes("[data-last-known]") || pane.dataset.lastKnown) ? pane : null) };
  Object.assign(p, {
    pod, els, pane, header: "", headers: 0, services: 0, podTop: { podId: live ? "p" : null, vm: null, sort: "cpu", filter: "" },
    cells, toasts: [], $$: () => cells, toast: (msg, kind) => p.toasts.push([msg, kind]), confirm: () => true,
    $: (sel) => (sel === "#modal-root" ? root : els[sel] || null),
    api: async (url) => (url === "/api/pods/p/top" ? p.top : p.list),
    renderSidebar() {}, syncPodSettingsHints() {}, terminalCtrlsForPod: () => [], updateGlobalAutoLockBannerSlot() {}, getVisibleTileLeaves: () => [],
    syncAutoLockWarnings() {}, syncPodTerminalsOnVMStatus() {}, loadPodVolumeUsage() {}, fetchPodServices() {}, isPodOwner: () => false,
    normalizeBashApprovalPolicy: () => ({}), bootHeldNoticeHTML: () => "", renderPodVolumeUsageStat: () => "", renderPodServicesPanel: () => "",
    renderHeader() { p.headers++; p.header = (pod.vm_status || {}).tmux_active ? p.terminalDot(pod.vm_status) : ""; },
  });
  const more = [
    code,
    slice("function processStateBadge(", "// withoutProcesses is"), slice("async function fetchPodTop(", "function botOptions("),
    slice("function fmtTimePlus(", "function processStateBadge("),
    slice("async function loadPodVMPane(", "// Disk used by the Pod's"), slice("function handlePodVMStatus(", "// takeVMStatus makes"),
  ];
  vm.runInContext(more.join("\n"), p);
  p.renderHeader();
  p.ask = async (answer) => { p.top = answer; await p.fetchPodTop("p"); };
  p.event = (payload) => p.handlePodVMStatus({ pod_id: "p", payload });
  return p;
}
const ACTIVE = { state: "active", tmux_active: true, processes: [{ pid: 7, command: "tmux" }] };

test("the terminal dot of the tile switcher is marked and cleared with the row", async () => {
  const p = open(ACTIVE, { live: false });
  assert.doesNotMatch(p.header, /stale/);
  p.event(UNKNOWN);
  assert.match(p.header, /stale.*last known/);
  p.event(UNKNOWN);
  assert.equal(p.headers, 2, "it is not made again for nothing");
  p.list = [{ id: "p", vm_status: ACTIVE }]; // asked again
  await p.timers[0]();
  assert.doesNotMatch(p.header, /stale/);
  p.event({ state: "active" });
  assert.equal(p.header, "");
});

test("a live top that is open when the sandbox stops answering says so, until it answers", async () => {
  for (const [status, says] of [[ACTIVE, /tmux/], [{ state: "reaped" }, /was stopped when last known/]]) {
    const p = open(status);
    const shown = () => Object.values(p.els).map((el) => el.innerHTML).join("\n");
    await p.ask(status);
    assert.match(shown(), /Live \(2s\)/);
    assert.doesNotMatch(shown(), /last known|No answer/);
    for (let i = 0; i < 2; i++) {
      await p.ask(UNKNOWN);
      assert.match(p.els["#pod-top-gauges"].innerHTML, new RegExp(`${status.state} \\(last known\\)`));
      assert.match(p.els["#pod-top-live"].innerHTML, /No answer from the sandbox/);
      assert.match(p.els["#pod-top-tbody"].innerHTML, says);
      assert.doesNotMatch(shown(), /Live \(2s\)|Container is stopped/);
      assert.match(p.podTerminalButton(p.pod), /last known/, "the row too");
    }
    await p.ask(status);
    assert.match(shown(), /Live \(2s\)/);
    assert.doesNotMatch(shown() + p.header, /last known|No answer|stale/);
  }
});

test("a paused live top follows whether the sandbox answers, and keeps its processes", async () => {
  const p = open(ACTIVE);
  await p.ask(ACTIVE);
  p.podTop.paused = true;
  p.event({ state: "active", tmux_active: true });
  p.event(UNKNOWN);
  assert.match(p.els["#pod-top-gauges"].innerHTML, /last known/);
  assert.match(p.els["#pod-top-tbody"].innerHTML, /tmux/);
  await p.ask(UNKNOWN);
  assert.match(p.els["#pod-top-tbody"].innerHTML, /tmux/, "an event without processes came between");
  p.event({ state: "active", tmux_active: true });
  assert.doesNotMatch(p.els["#pod-top-gauges"].innerHTML, /last known/);
  const none = open(undefined);
  await none.ask(UNKNOWN);
  assert.match(none.els["#pod-top-tbody"].innerHTML, /did not answer in time/);
});

test("the Container tab shows the last known state, and loads again when the sandbox answers", async () => {
  for (const [status, says] of [[ACTIVE, /active \(last known\)[^]*Not known: the sandbox does not answer/], [{ state: "reaped" }, /was stopped when last known/], [undefined, /Not known: the sandbox does not answer/]]) {
    const p = open(status, { live: false, tab: true });
    p.top = UNKNOWN;
    await p.loadPodVMPane("p", p.$("#modal-root"));
    assert.match(p.pane.innerHTML, says);
    p.top = ACTIVE;
    p.event(ACTIVE);
    await new Promise((r) => setTimeout(r));
    assert.doesNotMatch(p.pane.innerHTML, /last known|Not known/);
    assert.equal(p.pane.dataset.lastKnown, undefined);
  }
});

test("a list of processes that the page never had is not shown as an empty one", async () => {
  const known = { state: "active", user_procs: 2, active_turns: 1, cpu_percent: 5 }; // of an event
  const p = open(known);
  await p.ask(UNKNOWN);
  const all = () => Object.values(p.els).map((el) => el.innerHTML).join("\n");
  assert.match(p.els["#pod-top-tbody"].innerHTML, /Not known: the sandbox does not answer/);
  assert.match(all(), /active \(last known\)/);
  assert.match(all(), /User procs<\/span><span>—</);
  assert.doesNotMatch(all(), /No processes|Processes when last known/);
  await p.ask({ ...ACTIVE, user_procs: 1 });
  assert.match(all(), /User procs<\/span><span>1</);
  await p.ask({ state: "active", processes: [{ pid: 1, command: "sleep infinity" }] });
  await p.ask(UNKNOWN);
  assert.match(all(), /No processes/, "it had a list, of only the one that keeps the container");
  assert.match(all(), /Processes when last known/);

  const tab = open(known, { live: false, tab: true });
  tab.top = UNKNOWN;
  await tab.loadPodVMPane("p", tab.$("#modal-root"));
  assert.match(tab.pane.innerHTML, /Not known: the sandbox does not answer/);
  assert.match(tab.pane.innerHTML, /User procs<\/span><span>—</);
  assert.doesNotMatch(tab.pane.innerHTML, /No processes/);

  const none = open(undefined);
  await none.ask({ ...UNKNOWN, user_procs: 0, active_turns: 0, cpu_percent: 0 });
  assert.doesNotMatch(none.els["#pod-top-gauges"].innerHTML, /<span>0<|0\.0%/, "no figure is known");
});

test("while a kill waits for the sandbox its buttons are off, and it is not sent again", async () => {
  for (const fails of [false, true]) {
    const p = open(ACTIVE);
    await p.ask(ACTIVE);
    const cell = { dataset: { killCell: "p:7" } }, other = { dataset: { killCell: "p:8" }, innerHTML: "" };
    p.cells.push(cell, other);
    const sent = [];
    let answer;
    const api = p.api;
    p.api = (url, opts) => (opts ? (sent.push(url), new Promise((resolve, reject) => { answer = fails ? () => reject(new Error("no such process")) : () => resolve(ACTIVE); })) : api(url));
    const el = { dataset: { podId: "p" } };
    const kill = p.killPodPid(el, "7", "TERM");
    await p.killPodPid(el, "7", "KILL");
    assert.deepEqual(sent, ["/api/pods/p/processes/7/kill"]);
    assert.equal(cell.innerHTML.match(/ disabled>/g).length, 2);
    assert.match(cell.innerHTML, /waiting for the sandbox/);
    assert.equal(other.innerHTML, "");
    await p.ask(UNKNOWN);
    assert.match(p.els["#pod-top-tbody"].innerHTML, / disabled>.*waiting for the sandbox/s, "the table is made again meanwhile");
    answer();
    await kill;
    for (const html of [cell.innerHTML, p.killButtonsHTML("p", 7)]) assert.doesNotMatch(html, /disabled|waiting/);
    assert.equal(p.toasts[0][1], fails ? "error" : "ok");
  }
});

test("a paused live top is marked also when the list of the Pods tells it", async () => {
  const p = open(ACTIVE);
  await p.ask(ACTIVE);
  p.podTop.paused = true;
  p.takeVMStatus(p.pod, UNKNOWN);
  p.followVMStatus(p.pod);
  assert.match(p.els["#pod-top-gauges"].innerHTML, /active \(last known\)/);
  assert.match(p.els["#pod-top-live"].innerHTML, /Paused/);
  assert.match(p.els["#pod-top-tbody"].innerHTML, /tmux/);
  p.takeVMStatus(p.pod, ACTIVE);
  p.followVMStatus(p.pod);
  assert.doesNotMatch(p.els["#pod-top-gauges"].innerHTML, /last known/);
  assert.match(app, /syncPodSettingsHints\(\);\n    for \(const p of state\.pods\) followVMStatus\(p\);/, "refreshPods");
});

test("the button that has the focus in the header has it again when the header is redrawn", () => {
  const button = (attrs, id = "", part = null) => ({ tagName: "BUTTON", id, closest: () => part, attributes: Object.entries(attrs).map(([name, value]) => ({ name, value })) });
  const p = { document: {}, CSS: { escape: (s) => s.replace(/"/g, '\\"') } };
  const again = slice("function renderHeader()", "// headerFocusSelector finds");
  assert.match(again, /const focused = headerFocusSelector\(head\);\n  head\.innerHTML = /);
  assert.match(again, /fitHeaderToWidth\(\);\n  const again = focused \? head\.querySelector\(focused\) : null;\n  if \(again\) again\.focus\(/);
  vm.runInNewContext(slice("function headerFocusSelector(", "// Keep every header control"), p);
  const of = (el, inside = true) => { p.document.activeElement = el; return p.headerFocusSelector({ contains: () => inside }); };
  assert.equal(of(button({ class: "pane-dropdown-item", "data-action": "narrow-show-tile", "data-tile-id": 't"1' })), 'button[data-action="narrow-show-tile"][data-tile-id="t\\"1"]');
  assert.equal(of(button({ "data-action": "open-logs" }, "", { id: "user-menu-popover" })), '#user-menu-popover button[data-action="open-logs"]', "not the badge");
  assert.equal(of(button({ "data-action": "toggle-pane-menu" }, "pane-dropdown-btn")), "#pane-dropdown-btn");
  assert.equal(of(button({ "data-action": "x" }), false), "");
  assert.equal(of({ tagName: "INPUT", id: "x" }), "");
});

test("a paused live top without a list says that it has none, also once the sandbox answers", async () => {
  for (const known of [{ state: "active", user_procs: 2 }, undefined]) {
    const p = open(known);
    await p.ask(UNKNOWN);
    p.podTop.paused = true;
    p.event({ state: "active", user_procs: 2 }); // it has no list
    assert.match(p.els["#pod-top-tbody"].innerHTML, /Not known: the page has no list/);
    assert.doesNotMatch(p.els["#pod-top-tbody"].innerHTML, /No processes|does not answer/);
    assert.match(p.els["#pod-top-gauges"].innerHTML, />active<[^]*User procs<\/span><span>—</);
    await p.ask({ ...ACTIVE, user_procs: 1 });
    assert.match(p.els["#pod-top-tbody"].innerHTML, /tmux/);
    assert.match(p.els["#pod-top-gauges"].innerHTML, /User procs<\/span><span>1</);
  }
  const p = open(undefined);
  for (const none of [{ state: "reaped" }, { state: "locked", locked: true }]) {
    await p.ask({ ...none, user_procs: 0 });
    assert.match(p.els["#pod-top-gauges"].innerHTML, /User procs<\/span><span>0</, "nothing runs");
    assert.doesNotMatch(p.els["#pod-top-tbody"].innerHTML, /Not known/);
  }
});

const BUSY = { state: "active", container_id: "c1", processes_pending: true };

test("while a newer list is gathered the last one stays, with its age, and can be killed from", async () => {
  const p = open({ state: "active", processes: [{ pid: 99999, command: "with the engine's PID" }] });
  const rows = () => p.els["#pod-top-tbody"].innerHTML;
  const note = () => p.els["#pod-top-note"].innerHTML;
  await p.ask(BUSY);
  assert.match(rows(), /Gathering the processes…/);
  assert.doesNotMatch(rows(), /99999|Not known|No processes/);
  p.podTop.paused = true;
  p.renderPodTopUI();
  assert.match(rows(), /Not known: the page has no list/);
  p.podTop.paused = false;
  const list = { processes: ACTIVE.processes, container_id: "c1", user_procs: 1 };
  await p.ask({ ...BUSY, ...list, processes_age_seconds: 3 });
  assert.match(rows(), /tmux/);
  assert.doesNotMatch(note(), /gathering/, "it is not old yet");
  await p.ask({ ...BUSY, ...list, processes_age_seconds: 7.6 });
  assert.match(note(), /gathering… \(list 8 s old\)/);
  assert.match(rows(), /data-action="kill-pod-pid"/);
  assert.doesNotMatch(rows(), /disabled>/);
  assert.doesNotMatch(Object.values(p.els).map((el) => el.innerHTML).join("\n"), /last known|does not answer/);
  await p.ask({ ...BUSY, user_procs: 3 }); // the server has none any more
  assert.match(rows(), /tmux/);
  assert.match(note(), /list 8 s old/);
  assert.match(p.els["#pod-top-gauges"].innerHTML, /User procs<\/span><span>1</);
  await p.ask({ ...BUSY, container_id: "c2" });
  assert.match(rows(), /Gathering the processes…/, "of another container");
  await p.ask({ ...ACTIVE, ...list });
  assert.equal(note(), "");
});

test("the Container tab asks again until there is a list", async () => {
  const p = open({ state: "active", processes: [{ pid: 99999, command: "x" }] }, { live: false, tab: true });
  const root = p.$("#modal-root");
  let measured = 0;
  p.loadPodVolumeUsage = () => measured++;
  p.pane.isConnected = true;
  p.top = BUSY;
  await p.loadPodVMPane("p", root);
  assert.match(p.pane.innerHTML, /Gathering the processes…/);
  assert.equal(p.timers.length, 1);
  p.top = ACTIVE;
  await p.timers[0]();
  await new Promise((r) => setTimeout(r));
  assert.match(p.pane.innerHTML, /tmux/);
  assert.equal(p.timers.length, 1);
  assert.equal(measured, 1, "the volume is not measured again");
  p.top = BUSY;
  await p.loadPodVMPane("p", root);
  p.pane.hidden = true; // another tab is shown
  await p.timers[1]();
  assert.equal(p.timers.length, 3, "only looked again");
  assert.match(p.pane.innerHTML, /Gathering/);
  p.pane.isConnected = false; // closed
  p.top = ACTIVE;
  await p.timers[2]();
  assert.equal(p.timers.length, 3);
  assert.match(p.pane.innerHTML, /Gathering/);
});

const LIST = { ...BUSY, processes: ACTIVE.processes, user_procs: 1 };

test("the Container tab stops asking with a list or a failure from after it was opened", async () => {
  for (const [first, then, says] of [
    [{ ...LIST, processes_age_seconds: 30 }, { ...LIST, processes_age_seconds: 0.001 }, /tmux/],
    [{ ...LIST, processes_age_seconds: 0.001, processes_before_kill: true }, { ...LIST, processes_age_seconds: 0.001 }, /tmux/],
    [{ ...BUSY, processes_error: "an old one", processes_error_age_seconds: 30 }, { ...BUSY, processes_error: "cannot start", processes_error_age_seconds: 0.001 }, /Could not gather the processes: cannot start/],
  ]) {
    const p = open({ state: "active" }, { live: false, tab: true });
    p.pane.isConnected = true;
    p.top = first;
    await p.loadPodVMPane("p", p.$("#modal-root"));
    assert.equal(p.timers.length, 1, "older");
    await new Promise((r) => setTimeout(r, 5));
    p.top = then;
    await p.timers[0]();
    await new Promise((r) => setTimeout(r));
    assert.match(p.pane.innerHTML, says);
    assert.equal(p.timers.length, 1, "newer");
  }
});

test("why a gathering failed stays in the live top until one succeeds", async () => {
  const p = open({ state: "active" });
  const note = () => p.els["#pod-top-note"].innerHTML;
  for (const list of [BUSY, { ...LIST, processes_age_seconds: 3 }]) {
    for (let i = 0; i < 2; i++) {
      await p.ask({ ...list, processes_error: "cannot start the script", processes_error_age_seconds: 1 });
      assert.match(note(), /Could not gather the processes: cannot start the script/);
    }
    assert.match(p.els["#pod-top-tbody"].innerHTML, list === BUSY ? /Gathering/ : /tmux[^]*kill-pod-pid/);
  }
  await p.ask({ ...ACTIVE, container_id: "c1" });
  assert.equal(note(), "");
});

test("a completed list without processes says so, also while the next one is gathered", async () => {
  const p = open({ state: "active" });
  await p.ask({ state: "active", container_id: "c1" });
  assert.match(p.els["#pod-top-tbody"].innerHTML, /No processes\./);
  await p.ask(BUSY);
  assert.match(p.els["#pod-top-tbody"].innerHTML, /No processes\./);
  const fresh = open({ state: "active" });
  await fresh.ask({ ...BUSY, processes_age_seconds: 2 });
  assert.match(fresh.els["#pod-top-tbody"].innerHTML, /No processes\./);
  const tab = open({ state: "active" }, { live: false, tab: true });
  tab.top = { state: "active", container_id: "c1" };
  await tab.loadPodVMPane("p", tab.$("#modal-root"));
  assert.match(tab.pane.innerHTML, /No processes\./);
  assert.equal(tab.timers.length, 0);
});

test("a list from before a kill is marked until there is a newer one", async () => {
  const p = open({ state: "active" });
  const rows = () => p.els["#pod-top-tbody"].innerHTML;
  const old = { ...LIST, processes_age_seconds: 1, processes_before_kill: true };
  await p.ask({ ...ACTIVE, container_id: "c1" });
  const api = p.api;
  p.api = async (url, opts) => (opts ? old : api(url));
  await p.killPodPid({ dataset: { podId: "p" } }, "7", "TERM");
  assert.match(p.killButtonsHTML("p", 7), /TERM sent, waiting for a fresh list/);
  await p.ask(UNKNOWN);
  await p.ask(old);
  assert.match(rows(), /TERM sent, waiting for a fresh list/);
  assert.doesNotMatch(rows(), /disabled>/, "Force can follow");
  assert.match(p.els["#pod-top-note"].innerHTML, /waiting for a fresh one/);
  const other = open({ state: "active" }); // another page
  await other.ask(old);
  assert.match(other.els["#pod-top-note"].innerHTML, /waiting for a fresh one/);
  await p.ask({ ...LIST, processes_age_seconds: 1 });
  assert.doesNotMatch(rows() + p.els["#pod-top-note"].innerHTML, /sent|fresh/);
  assert.match(rows(), /tmux/);
});

test("nothing can be killed from a list of the engine, and the page says why", async () => {
  const p = open({ state: "active" }, { tab: true });
  const engine = { ...ACTIVE, container_id: "c1", processes_from_engine: true };
  await p.ask(engine);
  await p.ask(BUSY); // the server has it no more
  p.top = engine;
  await p.loadPodVMPane("p", p.$("#modal-root"));
  for (const html of [p.els["#pod-top-tbody"].innerHTML + p.els["#pod-top-note"].innerHTML, p.pane.innerHTML]) {
    assert.match(html, /tmux/);
    assert.match(html, /from the container engine/);
    assert.doesNotMatch(html, /kill-pod-pid/);
  }
  await p.ask({ ...ACTIVE, container_id: "c1" });
  assert.match(p.els["#pod-top-tbody"].innerHTML, /kill-pod-pid/);
});

test("a failure is worded the same however the page hears of it, and the list beside it has its age", async () => {
  const p = open({ state: "active" });
  const note = () => p.els["#pod-top-note"].innerHTML;
  const api = p.api;
  const fails = async () => {
    p.api = async () => { throw new Error("docker exec: cannot start"); };
    await p.fetchPodTop("p");
    p.api = api;
  };
  const none = open(undefined);
  none.api = async () => { throw new Error("docker exec: cannot start"); };
  await none.fetchPodTop("p");
  assert.match(none.els["#pod-top-note"].innerHTML, />Could not gather the processes: docker exec: cannot start</, "nothing is known at all");
  await p.ask(BUSY);
  await fails();
  const once = note();
  assert.match(once, />Could not gather the processes: docker exec: cannot start</);
  await p.ask({ ...BUSY, processes_error: "docker exec: cannot start", processes_error_age_seconds: 1 });
  assert.equal(note(), once);
  await p.ask({ ...ACTIVE, container_id: "c1" });
  p.podTop.vm.processes_at -= 7000;
  await fails();
  assert.match(note(), /cannot start · gathering… \(list 7 s old\)/);
  assert.match(p.els["#pod-top-tbody"].innerHTML, /tmux/);
  await p.ask({ ...ACTIVE, container_id: "c1" });
  assert.equal(note(), "");
  const tab = open({ state: "active" }, { live: false, tab: true });
  tab.api = async () => { throw new Error("docker exec: cannot start"); };
  await tab.loadPodVMPane("p", tab.$("#modal-root"));
  assert.match(tab.pane.innerHTML, />Could not gather the processes: docker exec: cannot start</);
});

test("a paused live top gets one list from after a kill by itself", async () => {
  const old = { ...LIST, processes_age_seconds: 1, processes_before_kill: true };
  const fresh = { state: "active", container_id: "c1", processes: [{ pid: 8, command: "vim" }] };
  const settle = () => new Promise((r) => setTimeout(r));
  const start = async (paused, answers) => {
    const p = open({ state: "active" });
    await p.ask({ ...ACTIVE, container_id: "c1" });
    p.podTop.paused = paused;
    p.asked = 0;
    p.api = async (url, opts) => {
      if (opts) return old;
      p.asked++;
      const answer = answers.shift();
      if (answer instanceof Error) throw answer;
      return answer;
    };
    await p.killPodPid({ dataset: { podId: "p" } }, "7", "TERM");
    await settle();
    return p;
  };
  const p = await start(true, [old, fresh]);
  assert.equal(p.asked, 1);
  assert.match(p.els["#pod-top-tbody"].innerHTML, /TERM sent, waiting for a fresh list/);
  assert.equal(p.timers.length, 1);
  p.timers[0]();
  await settle();
  assert.equal(p.asked, 2);
  assert.match(p.els["#pod-top-tbody"].innerHTML, /vim/);
  assert.doesNotMatch(p.els["#pod-top-tbody"].innerHTML, /sent, waiting/);
  assert.match(p.els["#pod-top-live"].innerHTML, /Paused/);
  assert.equal(p.timers.length, 1, "then no more");

  assert.equal((await start(false, [])).asked, 0, "the polling does it");
  for (const fails of [new Error("cannot start"), { ...old, processes_error: "cannot start", processes_error_age_seconds: 0 }]) {
    const q = await start(true, [fails]);
    assert.equal(q.asked, 1);
    assert.equal(q.timers.length, 0, "a failure ends it");
    assert.match(q.els["#pod-top-note"].innerHTML, /cannot start/);
  }
  const r = await start(true, [old]);
  r.podTop.podId = null; // closed
  r.timers[0]();
  await settle();
  assert.equal(r.asked, 1);
});

test("a failure with quotes in its text leaves the age of the list there", async () => {
  const p = open({ state: "active" });
  const why = `exec: "bash" can't <start> & "go"`;
  const api = p.api;
  p.api = async () => { throw new Error(why); };
  const note = () => p.els["#pod-top-note"].textContent;
  await p.fetchPodTop("p");
  assert.equal(note(), `Could not gather the processes: ${why}`);
  p.api = api;
  await p.ask({ ...ACTIVE, container_id: "c1" });
  p.podTop.vm.processes_at -= 7000;
  p.api = async () => { throw new Error(why); };
  await p.fetchPodTop("p");
  assert.equal(note(), `Could not gather the processes: ${why} · gathering… (list 7 s old)`);
  const locked = open({ state: "locked", locked: true });
  await locked.ask({ state: "locked", locked: true });
  locked.api = async () => { throw new Error(why); };
  await locked.fetchPodTop("p");
  assert.equal(locked.els["#pod-top-note"].textContent, `Could not gather the processes: ${why}`, "where no list is shown");
});

// killing is a page with a paused live top that has a list of the Pod. p.kill sends a signal,
// p.next has the page sleep until it asks again, sec seconds later. p.asked has the Pods asked for.
async function killing(answer) {
  const old = { ...LIST, processes_age_seconds: 1, processes_before_kill: true };
  const p = open({ state: "active" });
  const settle = () => new Promise((r) => setTimeout(r));
  let skew = 0;
  p.Date = class extends Date { static now() { return Date.now() + skew; } };
  await p.ask({ ...ACTIVE, container_id: "c1" });
  p.podTop.paused = true;
  p.asked = [];
  p.answer = answer || old;
  p.api = async (url, opts) => {
    if (opts) return old;
    p.asked.push(url.split("/")[3]);
    return p.answer;
  };
  p.old = old;
  p.kill = async (podId = "p") => { await p.killPodPid({ dataset: { podId } }, "7", "TERM"); await settle(); };
  p.next = async (sec) => { skew += sec * 1000; for (const f of p.timers.splice(0)) f(); await settle(); };
  return p;
}

test("a paused live top gets its list after a kill also while that of another Pod had none", async () => {
  const p = await killing();
  p.state.pods.push({ id: "q", vm_status: { state: "active" } });
  await p.kill("p");
  assert.deepEqual(p.asked, ["p"]);
  Object.assign(p.podTop, { podId: "q", vm: { ...ACTIVE, container_id: "c1" } });
  await p.kill("q");
  assert.deepEqual(p.asked, ["p", "q"]);
  await p.next(1);
  assert.deepEqual(p.asked, ["p", "q", "q"], "that of p has ended");
  p.answer = { state: "active", container_id: "c1", processes: [{ pid: 8, command: "vim" }] };
  await p.next(1);
  assert.match(p.els["#pod-top-tbody"].innerHTML, /vim/);
  assert.equal(p.timers.length, 0);
});

test("a paused live top asks for a list after a kill for a minute, one request at a time", async () => {
  const p = await killing();
  await p.kill();
  await p.next(50);
  assert.equal(p.asked.length, 2);
  await p.kill();
  assert.equal(p.asked.length, 2, "one asks already");
  assert.equal(p.timers.length, 1);
  await p.next(20);
  assert.equal(p.asked.length, 3, "the minute is that of the last kill");
  await p.next(35);
  assert.equal(p.asked.length, 4);
  await p.next(10);
  assert.equal(p.asked.length, 4, "it is over");
  assert.equal(p.timers.length, 0);
  await p.kill();
  assert.equal(p.asked.length, 5, "a kill begins another");
});

test("a failure from before a kill does not end the asking after it", async () => {
  const p = await killing();
  p.answer = { ...p.old, processes_error: "an old one", processes_error_age_seconds: 30 };
  await p.kill();
  assert.equal(p.timers.length, 1);
  p.answer = { ...p.old, processes_error: "a new one", processes_error_age_seconds: 0 };
  await p.next(1);
  assert.equal(p.asked.length, 2);
  assert.equal(p.timers.length, 0);
});
