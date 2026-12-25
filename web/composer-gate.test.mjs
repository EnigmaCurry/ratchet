// node --test web/composer-gate.test.mjs — app.js applies the per-bot rule of
// isBotChatBlocked (web/llm-models.js) to the composers on the page.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";
import { isBotChatBlocked } from "./llm-models.js";
import { BOT_FIELDS, POD_FIELDS, takeRecord, withEvents, latestAnswer } from "./settings-form.js";

const here = dirname(fileURLToPath(import.meta.url));
const appJS = readFileSync(join(here, "app.js"), "utf8");

// The source of a top-level function of app.js.
function fn(name) {
  const m = new RegExp(`^(?:async )?function ${name}\\(`, "m").exec(appJS);
  assert.ok(m, `app.js has no function ${name}`);
  const end = appJS.indexOf("\n}\n", m.index);
  assert.ok(end > m.index, `no end of function ${name}`);
  return appJS.slice(m.index, end + 3);
}

const FUNCTIONS = [
  "isTaskBot", "nestedTasks", "findBot", "findParentBot", "findPodForBot",
  "composerPlaceholderText", "setComposerPlaceholder", "renderComposer", "submitComposer",
  "isBotLLMBlocked", "syncComposerLLMGate", "refreshAccountLLMCache", "handleBotUpdated",
  "refreshPods", "reconcileMountedTileEl", "restoreLiveStateAfterReconnect",
];

const SETUP = "Set up a default AI model to chat with this bot…";
const MODELS = {
  default_llm_model_id: "",
  endpoints: [{ id: "e1", enabled: true }],
  models: [{ id: "m1", endpoint_id: "e1", endpoint_group: "ep-1", model_id: "one", enabled: true, supports_tools: true }],
  granted_models: [],
};
const bot = (id, x = {}) => ({ id, kind: "bot", llm_model_id: "", task_llm_model_id: "", tasks: [], ...x });
const task = (id, parent, x = {}) => ({ id, kind: "task", parent_bot_id: parent, llm_model_id: "", ...x });
const roster = () => [{
  id: "p1", owner_user_id: "u1",
  bots: [
    bot("plain", { tasks: [task("t-plain", "plain"), task("t-own", "plain", { llm_model_id: "m1" })] }),
    bot("pinned", { llm_model_id: "m1", tasks: [task("t-pinned", "pinned")] }),
    bot("taskmodel", { task_llm_model_id: "m1", tasks: [task("t-default", "taskmodel")] }),
  ],
}];
// What the server answers without an account default: 409 for these alone.
const REFUSED = { plain: true, "t-plain": true, "t-own": false, pinned: false, "t-pinned": false, taskmodel: true, "t-default": false };

// A mounted composer, as far as the gate touches it.
function fakeComposer(botId, blocked) {
  const classes = new Set(blocked ? ["composer", "llm-gated"] : ["composer"]);
  const wrap = { dataset: {} };
  const ta = { disabled: blocked, placeholder: "", value: "hi", closest: () => wrap };
  const send = { disabled: blocked };
  const gate = { hidden: !blocked };
  return {
    botId, wrap, ta, send, gate, dataset: { botId },
    classList: {
      contains: (c) => classes.has(c),
      toggle: (c, on) => void (on ? classes.add(c) : classes.delete(c)),
    },
    querySelector: (s) => ({ ".composer-llm-gate": gate, ".composer-input": ta, ".composer-send-btn": send })[s] || null,
  };
}

// The real functions with everything else in app.js a no-op.
function load(over = {}) {
  const env = {
    isBotChatBlocked, BOT_FIELDS, POD_FIELDS, takeRecord, withEvents, latestAnswer,
    accountLLMCache: MODELS,
    state: { me: { user: "u1", llm_ready: false }, pods: roster(), streams: new Map(), userMenuOpen: false },
    composers: [],
    COMPOSER_CONTROLS: [],
    composerSubmitInFlight: new Set(),
    initialDeepLinkHandled: true,
    $$: (sel) => (sel === "#main .composer" ? env.composers : []),
    botLabel: (b) => b.id,
    escAttr: String,
    getAttachments: () => [],
    getVisibleTileLeaves: () => [],
    collectChatTileLeaves: () => [{}],
    taskMetadataFromRecord: () => ({}),
    restoreWatch: { podsListed() {} },
    ...over,
  };
  const noop = () => undefined;
  const scope = new Proxy(env, {
    has: (t, k) => typeof k === "string" && (k in t || !(k in globalThis)),
    get: (t, k) => (k === Symbol.unscopables ? undefined : k in t ? t[k] : noop),
  });
  const names = FUNCTIONS;
  const fns = new Function("scope", `with (scope) { ${names.map(fn).join("\n")}; return { ${names.join(", ")} }; }`)(scope);
  return { env, fns };
}

function assertGate(comp, blocked, label) {
  assert.deepEqual(
    { noticeHidden: comp.gate.hidden, input: comp.ta.disabled, send: comp.send.disabled },
    { noticeHidden: !blocked, input: blocked, send: blocked },
    label,
  );
}

test("each bot's composer is rendered by its own model, not the account's default alone", () => {
  const { env, fns } = load();
  for (const [id, refused] of Object.entries(REFUSED)) {
    const html = fns.renderComposer(fns.findBot(id));
    assert.equal(/class="composer llm-gated"/.test(html), refused, `${id}: gated`);
    assert.equal(/class="composer-llm-gate" hidden>/.test(html), !refused, `${id}: notice hidden`);
    assert.equal(/<textarea[^>]* disabled>/.test(html), refused, `${id}: input disabled`);
    assert.equal(html.includes(SETUP), refused, `${id}: placeholder`);
  }
  env.state.me.llm_ready = true;
  assert.doesNotMatch(fns.renderComposer(fns.findBot("plain")), /llm-gated/);
});

test("mounted composers follow the default model, each by its own bot", () => {
  const { env, fns } = load();
  env.composers = Object.keys(REFUSED).map((id) => fakeComposer(id, false));
  fns.syncComposerLLMGate();
  for (const c of env.composers) assertGate(c, REFUSED[c.botId], c.botId);
  env.state.me.llm_ready = true;
  fns.syncComposerLLMGate();
  for (const c of env.composers) assertGate(c, false, `${c.botId} with a default`);
});

test("a composer whose block does not change keeps its placeholder", () => {
  const { env, fns } = load();
  const c = fakeComposer("pinned", false);
  c.ta.placeholder = "Type your project / task to interview about…";
  env.composers = [c];
  fns.syncComposerLLMGate();
  assert.equal(c.ta.placeholder, "Type your project / task to interview about…");
});

test("a bot update blocks and frees the bot's composer and its tasks'", () => {
  const { env, fns } = load();
  env.composers = [fakeComposer("plain", true), fakeComposer("t-plain", true)];
  fns.handleBotUpdated({ bot_id: "plain", payload: { id: "plain", llm_model_id: "m1" } });
  for (const c of env.composers) assertGate(c, false, `${c.botId} gained a model`);
  fns.handleBotUpdated({ bot_id: "plain", payload: { id: "plain", llm_model_id: "" } });
  for (const c of env.composers) assertGate(c, true, `${c.botId} lost it`);
});

test("the model list arriving late settles a task with its own model", async () => {
  const { env, fns } = load({ accountLLMCache: null, api: async () => ({ ...MODELS, models: [] }) });
  env.composers = [fakeComposer("t-own", false)];
  fns.syncComposerLLMGate();
  assertGate(env.composers[0], false, "list not loaded: the server decides");
  await fns.refreshAccountLLMCache();
  assertGate(env.composers[0], true, "its model is gone, so it is on the missing default");
});

test("sending is stopped only for a blocked bot", async () => {
  for (const [id, refused] of Object.entries(REFUSED)) {
    const seen = [];
    const { env, fns } = load({
      document: {},
      openLLMOnboardingModal: () => seen.push("onboarding"),
      // The next thing after the gate; ends the call there.
      isPodLocked: () => true,
      openUnlockPodModal: () => seen.push("passed"),
    });
    env.resolveTileEl = () => fakeComposer(id, false);
    env.botForTileEl = () => fns.findBot(id);
    await fns.submitComposer();
    assert.deepEqual(seen, [refused ? "onboarding" : "passed"], id);
  }
});

// A page showing botId, already mounted, that reconnects to a server with pods.
function mountedPage(botId, blocked, pods, over = {}) {
  const { env, fns } = load({
    api: async (path) => ({ "/api/pods": pods, "/api/account/llm": MODELS })[path],
    isToolTileLeaf: () => false,
    restoreWatch: { podsListed() {} },
    ...over,
  });
  const comp = fakeComposer(botId, blocked);
  const slot = { hidden: false, querySelector: (s) => (s === ".composer" ? comp : comp.querySelector(s)) };
  const tileEl = {
    dataset: { mountedKey: `bot:${botId}` },
    classList: { toggle() {} },
    querySelector: (s) => (s === ".thread-composer-slot" ? slot : null),
  };
  env.composers = [comp];
  env.resolveLeafBotAndPod = () => ({ bot: fns.findBot(botId), pod: fns.findPodForBot(botId) });
  env.renderMain = () => fns.reconcileMountedTileEl(tileEl, { id: "L1" }, false);
  return { env, fns, comp };
}

test("a pod refresh frees a bot given its own model while the page was disconnected", async () => {
  const pods = roster();
  pods[0].bots[0].llm_model_id = "m1";
  for (const id of ["plain", "t-plain"]) {
    const { fns, comp } = mountedPage(id, true, pods);
    await fns.refreshPods();
    assertGate(comp, false, id);
    assert.equal(comp.ta.placeholder, `Message ${id}…`);
    assert.equal(comp.wrap.dataset.placeholder, `Message ${id}…`);
  }
});

test("a pod refresh blocks a bot that lost its own model, and says so in the input", async () => {
  const pods = roster();
  pods[0].bots[1].llm_model_id = "";
  const { fns, comp } = mountedPage("pinned", false, pods);
  await fns.refreshPods();
  assertGate(comp, true, "pinned");
  assert.equal(comp.ta.placeholder, SETUP);
});

test("a blocked composer keeps the setup placeholder through a pod refresh", async () => {
  const { fns, comp } = mountedPage("plain", true, roster());
  await fns.refreshPods();
  assertGate(comp, true, "plain");
  assert.equal(comp.ta.placeholder, SETUP);
  assert.equal(comp.wrap.dataset.placeholder, SETUP);
});

test("a reconnect reads the model list again: a task's new model may be on it", async () => {
  const { env, fns, comp } = mountedPage("t-own", true, roster(), { accountLLMCache: { ...MODELS, models: [] } });
  env.syncOnResume = () => fns.refreshPods();
  await fns.restoreLiveStateAfterReconnect();
  assertGate(comp, false, "t-own");
});
