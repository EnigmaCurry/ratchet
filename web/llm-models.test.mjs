import test from "node:test";
import assert from "node:assert/strict";
import {
  isBotChatBlocked,
  parseModelUnavailableNotice,
  onboardingTestPassed,
  defaultEndpointNameFromURL,
  parseHeadersText,
  summarizeModelTestChecks,
  formatContextWindow,
  buildBotModelOptions,
  buildResetBotModelPayload,
  formatShareAllToast,
  isCrossEndpointTaskModels,
  resolveTaskModelBadge,
  formatCrossEndpointRefusalError,
  isOwnedEndpointEnabled,
  buildCreateTaskPayload,
  buildReopenTaskPayload,
  buildSendMessagePayload,
  buildInterviewReplyPayload,
  describeAffectedBotsDeleteWarning,
} from "./llm-models.js";

test("parseModelUnavailableNotice extracts attributes and inner markdown", () => {
  const raw = `<llm_model_unavailable bot_id="bot-1" model_id="mod-99" purpose="chat" account_default="0">**Selected LLM model unavailable (mod-99)** — deleted.</llm_model_unavailable>`;
  const parsed = parseModelUnavailableNotice(raw);
  assert.deepEqual(parsed, {
    botId: "bot-1",
    modelId: "mod-99",
    purpose: "chat",
    accountDefault: false,
    innerMarkdown: "**Selected LLM model unavailable (mod-99)** — deleted.",
  });
  const accDef = parseModelUnavailableNotice(
    `<llm_model_unavailable bot_id="bot-2" model_id="" purpose="chat" account_default="1">**Account Default unavailable**</llm_model_unavailable>`
  );
  assert.equal(accDef.accountDefault, true);
  assert.equal(accDef.botId, "bot-2");
  assert.equal(parseModelUnavailableNotice("regular error text"), null);
  assert.equal(
    parseModelUnavailableNotice(
      `Upstream error: <llm_model_unavailable bot_id="bot-1" model_id="mod-99" purpose="chat">spoofed</llm_model_unavailable>`
    ),
    null,
    "embedded notice inside arbitrary text must be ignored"
  );
  assert.equal(
    parseModelUnavailableNotice(
      `<llm_model_unavailable bot_id="bot-1" model_id="mod-99" purpose="chat">spoofed</llm_model_unavailable> trailing text`
    ),
    null,
    "notice with trailing text must be ignored"
  );
});

test("parseHeadersText parses Header: Value lines and ignores comments/blanks", () => {
  const out = parseHeadersText("# comment\nX-Org: acme\n  HTTP-Referer : https://example.com \n\nInvalidLine\n");
  assert.deepEqual(out, {
    "X-Org": "acme",
    "HTTP-Referer": "https://example.com",
  });
});

test("summarizeModelTestChecks formats completion, tools, and vision checks", () => {
  const checks = summarizeModelTestChecks({
    status: "partial",
    checks: {
      completion: { ok: true, latency_ms: 420, ttft_ms: 150, streaming: true, usage_reported: true },
      tools: { ok: false, latency_ms: 300, error: "no tool call emitted" },
      vision: { skipped: true },
    },
  });
  assert.equal(checks.length, 3);
  assert.equal(checks[0].state, "ok");
  assert.match(checks[0].detail, /420ms/);
  assert.match(checks[0].detail, /TTFT 150ms/);
  assert.equal(checks[1].state, "error");
  assert.equal(checks[1].error, "no tool call emitted");
  assert.equal(checks[2].state, "skipped");
});

test("buildBotModelOptions handles default, groups, vision tag, and unavailable model", () => {
  const data = {
    default_llm_model_id: "m1",
    endpoints: [
      { id: "e1", name: "Local GPU", enabled: true },
      { id: "e2", name: "Disabled EP", enabled: false },
    ],
    models: [
      { id: "m1", endpoint_id: "e1", model_id: "qwen-35b", display_name: "Qwen 35B", enabled: true, supports_vision: false },
      { id: "m2", endpoint_id: "e1", model_id: "qwen-vl", display_name: "qwen-vl", enabled: true, supports_vision: true },
      { id: "m3", endpoint_id: "e2", model_id: "off", display_name: "Off", enabled: true },
    ],
  };

  const chatOpts = buildBotModelOptions(data, "", { default_model: "env" }, { kind: "chat" });
  assert.equal(chatOpts.defaultOption.label, "Account default (Qwen 35B · Local GPU)");
  assert.equal(chatOpts.unavailableOption, null);
  assert.equal(chatOpts.groups.length, 1);
  assert.equal(chatOpts.groups[0].items.length, 2);

  const missingOpts = buildBotModelOptions(data, "deleted-id", {}, { kind: "chat" });
  assert.ok(missingOpts.unavailableOption);
  assert.equal(missingOpts.unavailableOption.value, "deleted-id");
  assert.match(missingOpts.unavailableOption.label, /Unavailable model/);

  const visOpts = buildBotModelOptions(data, "m2", {}, { kind: "vision" });
  assert.equal(visOpts.defaultOption.label, "Same as Model");
  assert.match(visOpts.groups[0].items[1].label, /\[vision\]/);

  const visWithDefault = buildBotModelOptions({ ...data, default_vision_llm_model_id: "m2" }, "", {}, { kind: "vision" });
  assert.equal(visWithDefault.defaultOption.label, "Account default vision (qwen-vl · Local GPU)");

  const visWithMeDefault = buildBotModelOptions({ endpoints: [], models: [], granted_models: [] }, "", { default_vision_llm_model_name: "Shared VL" }, { kind: "vision" });
  assert.equal(visWithMeDefault.defaultOption.label, "Account default vision (Shared VL)");

  // Unconfigured account default shows "(not configured)", never server fallback.
  const emptyOpts = buildBotModelOptions({ endpoints: [], models: [], granted_models: [] }, "", {}, { kind: "chat" });
  assert.equal(emptyOpts.defaultOption.label, "Account default (not configured)");

  // Granted models appear under "Shared with you" and resolve Account Default label.
  const grantedOpts = buildBotModelOptions(
    {
      default_llm_model_id: "g1",
      endpoints: [],
      models: [],
      granted_models: [{ id: "g1", model_id: "shared-qwen", display_name: "Shared Qwen", shared_by: "@admin", enabled: true }],
    },
    "g1",
    {},
    { kind: "chat" }
  );
  assert.equal(grantedOpts.defaultOption.label, "Account default (Shared Qwen)");
  assert.equal(grantedOpts.unavailableOption, null);
  assert.equal(grantedOpts.groups.length, 1);
  assert.equal(grantedOpts.groups[0].label, "Shared with you");
  assert.match(grantedOpts.groups[0].items[0].label, /\(shared by @admin\)/);
});

test("onboardingTestPassed requires both completion and tools checks to succeed", () => {
  assert.equal(
    onboardingTestPassed({
      status: "ok",
      checks: {
        completion: { ok: true, skipped: false },
        tools: { ok: true, skipped: false },
        vision: { skipped: true },
      },
    }),
    true
  );
  assert.equal(
    onboardingTestPassed({
      status: "partial",
      checks: {
        completion: { ok: true, skipped: false },
        tools: { ok: false, skipped: false, error: "no tool call" },
      },
    }),
    false
  );
  assert.equal(
    onboardingTestPassed({
      status: "error",
      checks: {
        completion: { ok: false, skipped: false },
        tools: { ok: true, skipped: false },
      },
    }),
    false
  );
  assert.equal(onboardingTestPassed(null), false);
});

test("defaultEndpointNameFromURL derives hostname or fallback label", () => {
  assert.equal(defaultEndpointNameFromURL("https://api.openai.com/v1"), "api.openai.com");
  assert.equal(defaultEndpointNameFromURL("http://127.0.0.1:8080/v1"), "127.0.0.1");
  assert.equal(defaultEndpointNameFromURL("not-a-url"), "My LLM Endpoint");
});

test("formatContextWindow formats token counts cleanly", () => {
  assert.equal(formatContextWindow(0), "default");
  assert.equal(formatContextWindow(131072), "128k");
  assert.equal(formatContextWindow(262144), "256k");
  assert.equal(formatContextWindow(128000), "128k");
});

test("buildResetBotModelPayload sends full bot fields without wiping metadata", () => {
  const bot = {
    id: "bot-1",
    name: "coder",
    display_name: "Senior Coder",
    description: "Builds code",
    system_prompt: "You are a Go expert.",
    model: "legacy-m",
    vision_model: "legacy-v",
    llm_model_id: "deleted-chat",
    vision_llm_model_id: "kept-vision",
    reasoning_effort: "high",
    temperature: 0.4,
    context_window: 65536,
    default_cwd: "/workspace/src",
    disabled_skills: ["web-search"],
    tts_enabled: true,
    tts_voice: "nova",
    tts_style: "brief",
    tts_style_prompt: "",
    avatar_head: "ratchet",
    avatar_config: "{\"theme\":\"amber\"}",
    archived: false,
    disable_auto_tasks: true,
  };
  const chatReset = buildResetBotModelPayload(bot, "chat");
  assert.equal(chatReset.llm_model_id, "");
  assert.equal(chatReset.vision_llm_model_id, "kept-vision");
  assert.equal(chatReset.display_name, "Senior Coder");
  assert.equal(chatReset.description, "Builds code");
  assert.equal(chatReset.system_prompt, "You are a Go expert.");
  assert.equal(chatReset.vision_model, "legacy-v");
  assert.equal(chatReset.reasoning_effort, "high");
  assert.deepEqual(chatReset.disabled_skills, ["web-search"]);
  assert.equal(chatReset.disable_auto_tasks, true);
  assert.equal("env" in chatReset, false);

  const visionReset = buildResetBotModelPayload(bot, "vision");
  assert.equal(visionReset.llm_model_id, "deleted-chat");
  assert.equal(visionReset.vision_llm_model_id, "");
});

test("formatShareAllToast reports newly granted users and defaults_set without double-counting", () => {
  assert.equal(
    formatShareAllToast({ granted_count: 1, defaults_set: 2 }),
    "Shared with 1 new user (default set for 2)",
  );
  assert.equal(
    formatShareAllToast({ granted_count: 2, defaults_set: 0 }),
    "Shared with 2 new users",
  );
  assert.equal(
    formatShareAllToast({ granted_count: 0, defaults_set: 1 }),
    "Shared with 0 new users (default set for 1)",
  );
  assert.equal(formatShareAllToast(null), "Shared with all users");
});

test("buildBotModelOptions kind=task filters to enabled tool-capable models and hides inaccessible IDs", () => {
  const llmData = {
    default_llm_model_id: "m-a",
    endpoints: [{ id: "ep1", name: "Local", enabled: true }],
    models: [
      { id: "m-a", endpoint_id: "ep1", endpoint_group: "ep-1", model_id: "a", display_name: "Model A", enabled: true, supports_tools: true },
      { id: "m-notool", endpoint_id: "ep1", endpoint_group: "ep-1", model_id: "nt", display_name: "NoTool", enabled: true, supports_tools: false },
      { id: "m-off", endpoint_id: "ep1", endpoint_group: "ep-1", model_id: "off", display_name: "Off", enabled: false, supports_tools: true },
    ],
    granted_models: [
      { id: "m-g-ok", endpoint_group: "ep-2", model_id: "g-ok", display_name: "Granted Tool", shared_by: "@admin", enabled: true, supports_tools: true },
      { id: "m-g-notool", endpoint_group: "ep-2", model_id: "g-nt", display_name: "Granted NoTool", shared_by: "@admin", enabled: true, supports_tools: false },
    ],
  };
  const opts = buildBotModelOptions(llmData, "", null, { kind: "task" });
  assert.equal(opts.defaultOption.label, "Inherit from bot model");
  const allVals = opts.groups.flatMap((g) => g.items.map((i) => i.value));
  assert.deepEqual(allVals, ["m-a", "m-g-ok"]);

  // Inaccessible model ID must NOT leak its ID, name, or grantor.
  const hidden = buildBotModelOptions(llmData, "secret-model-id-xyz", null, { kind: "task" });
  assert.ok(hidden.unavailableOption);
  assert.equal(hidden.unavailableOption.label, "⚠ unavailable model");
  assert.equal(hidden.unavailableOption.label.includes("secret-model-id-xyz"), false);
});

test("isCrossEndpointTaskModels and resolveTaskModelBadge handle endpoint_group and non-leaking fallback label", () => {
  const llmData = {
    default_llm_model_id: "m-a1",
    endpoints: [{ id: "ep1", name: "Local", enabled: true }],
    models: [
      { id: "m-a1", endpoint_id: "ep1", endpoint_group: "ep-1", model_id: "a1", display_name: "Model A1", enabled: true, supports_tools: true },
      { id: "m-a2", endpoint_id: "ep1", endpoint_group: "ep-1", model_id: "a2", display_name: "Model A2", enabled: true, supports_tools: true },
    ],
    granted_models: [
      { id: "m-b1", endpoint_group: "ep-2", model_id: "b1", display_name: "Model B1", shared_by: "@admin", enabled: true, supports_tools: true },
    ],
  };

  assert.equal(isCrossEndpointTaskModels(llmData, "m-a1", "", null), false);
  assert.equal(isCrossEndpointTaskModels(llmData, "m-a1", "m-a2", null), false);
  assert.equal(isCrossEndpointTaskModels(llmData, "m-a1", "m-b1", null), true);
  assert.equal(isCrossEndpointTaskModels(llmData, "", "m-b1", null), true);

  const parent = { id: "b1", kind: "bot", llm_model_id: "m-a1", task_llm_model_id: "" };
  // Inheriting parent -> no badge.
  assert.equal(resolveTaskModelBadge({ id: "t1", kind: "task", llm_model_id: "" }, parent, llmData, null), null);
  // Same model as parent -> no badge.
  assert.equal(resolveTaskModelBadge({ id: "t1", kind: "task", llm_model_id: "m-a1" }, parent, llmData, null), null);
  // Different accessible model -> shows display name.
  const b1 = resolveTaskModelBadge({ id: "t1", kind: "task", llm_model_id: "m-b1" }, parent, llmData, null);
  assert.equal(b1.label, "Model B1");
  assert.equal(b1.unavailable, false);
  // Inherited from parent.task_llm_model_id -> shows display name.
  const b2 = resolveTaskModelBadge({ id: "t2", kind: "task", llm_model_id: "" }, { ...parent, task_llm_model_id: "m-a2" }, llmData, null);
  assert.equal(b2.label, "Model A2");
  assert.equal(b2.unavailable, false);
  // Inaccessible model -> shows "unavailable model" with no leak.
  const b3 = resolveTaskModelBadge({ id: "t3", kind: "task", llm_model_id: "foreign-secret-id" }, parent, llmData, null);
  assert.equal(b3.label, "unavailable model");
  assert.equal(b3.unavailable, true);
  assert.equal(b3.title.includes("foreign-secret-id"), false);

  // Sticky holds_parent_context: cross-endpoint with share off stays on parent's model -> amber badge consistent with fallback.
  const bHeld = resolveTaskModelBadge({ id: "t4", kind: "task", llm_model_id: "m-b1", holds_parent_context: true }, parent, llmData, null);
  assert.ok(bHeld);
  assert.equal(bHeld.label, "parent model");
  assert.equal(bHeld.unavailable, true);
  assert.equal(bHeld.heldOnParent, true);
  // Sticky holds_parent_context: same-endpoint override still runs on m-a2 -> shows badge.
  const bSame = resolveTaskModelBadge(
    { id: "t4", kind: "task", llm_model_id: "", holds_parent_context: true },
    { ...parent, task_llm_model_id: "m-a2", task_share_parent_context: false },
    llmData,
    null,
  );
  assert.equal(bSame.label, "Model A2");
  // Sticky holds_parent_context: cross-endpoint WITH share on runs on m-b1 -> shows badge.
  const bShared = resolveTaskModelBadge(
    { id: "t4", kind: "task", llm_model_id: "m-b1", holds_parent_context: true },
    { ...parent, task_share_parent_context: true },
    llmData,
    null,
  );
  assert.equal(bShared.label, "Model B1");

  // U6: Owned model on a disabled endpoint shows amber "unavailable model" badge (matching runtime fallback).
  const llmDisabledEp = {
    ...llmData,
    endpoints: [
      { id: "ep1", name: "Local", enabled: true },
      { id: "ep-off", name: "Disabled EP", enabled: false },
    ],
    models: [
      ...llmData.models,
      { id: "m-epoff", endpoint_id: "ep-off", endpoint_group: "ep-3", model_id: "epoff", display_name: "EP Off Model", enabled: true, supports_tools: true },
    ],
  };
  assert.equal(isOwnedEndpointEnabled(llmDisabledEp, llmDisabledEp.models[2]), false);
  const bEpOff = resolveTaskModelBadge({ id: "t5", kind: "task", llm_model_id: "m-epoff" }, parent, llmDisabledEp, null);
  assert.equal(bEpOff.label, "unavailable model");
  assert.equal(bEpOff.unavailable, true);
  const optsEpOff = buildBotModelOptions(llmDisabledEp, "m-epoff", null, { kind: "task" });
  assert.ok(optsEpOff.unavailableOption && optsEpOff.unavailableOption.label.includes("endpoint disabled"));

  // U1: buildCreateTaskPayload forwards llm_model_id and confirm_cross_endpoint while omitting blanks.
  assert.deepEqual(
    buildCreateTaskPayload({ title: "Audit", prompt: "Check logs", llm_model_id: " m-b1 ", confirm_cross_endpoint: true }),
    { title: "Audit", prompt: "Check logs", llm_model_id: "m-b1", confirm_cross_endpoint: true },
  );
  assert.deepEqual(
    buildCreateTaskPayload({ title: " ", prompt: "Hi", llm_model_id: "", confirm_cross_endpoint: false }),
    { prompt: "Hi" },
  );

  // 403/409/423 refusal formatter always gives a clear human reason, never a bare HTTP status.
  assert.equal(
    formatCrossEndpointRefusalError({ status: 403, message: "Only the Pod owner may enable cross-endpoint parent context sharing." }),
    "Only the Pod owner may enable cross-endpoint parent context sharing.",
  );
  assert.equal(
    formatCrossEndpointRefusalError({ status: 403, message: "403 Forbidden" }, "Only the Pod owner may choose a cross-endpoint model here."),
    "Only the Pod owner may choose a cross-endpoint model here.",
  );
  assert.equal(
    formatCrossEndpointRefusalError({ status: 423, message: "423 Locked" }),
    "This encrypted Pod is locked. Unlock it before changing model settings.",
  );

  // R3-D1: Viewer without access to an owner's private model (even with holds_parent_context=true)
  // sees generic "unavailable model" badge, never any model name or wire ID.
  const bPrivNoAccess = resolveTaskModelBadge(
    { id: "t-priv", kind: "task", llm_model_id: "m-owner-private", holds_parent_context: true },
    parent,
    llmData,
    null,
  );
  assert.equal(bPrivNoAccess.label, "unavailable model");
  assert.equal(bPrivNoAccess.unavailable, true);
  assert.ok(!bPrivNoAccess.title.includes("m-owner-private"));

  // R3-D2 / B3-D1 / B3-D2: reopen, message, and interview-reply payload builders.
  assert.equal(buildReopenTaskPayload(), undefined);
  assert.equal(buildReopenTaskPayload({ confirm_cross_endpoint: false }), undefined);
  assert.deepEqual(buildReopenTaskPayload({ confirm_cross_endpoint: true }), { confirm_cross_endpoint: true });
  assert.deepEqual(buildSendMessagePayload("hello"), { content: "hello" });
  assert.deepEqual(buildSendMessagePayload("hello", { confirm_cross_endpoint: false }), { content: "hello" });
  assert.deepEqual(buildSendMessagePayload("hello", { confirm_cross_endpoint: true }), { content: "hello", confirm_cross_endpoint: true });
  assert.deepEqual(buildInterviewReplyPayload({ interview_id: "iv-1", answers: [] }), { interview_id: "iv-1", answers: [] });
  assert.deepEqual(
    buildInterviewReplyPayload({ interview_id: "iv-1", answers: [] }, { confirm_cross_endpoint: true }),
    { interview_id: "iv-1", answers: [], confirm_cross_endpoint: true },
  );

  // Behaviour R2 nit: truthful Delete Model dialog wording for tasks-only, mixed, and chat/vision-only bots.
  const tasksOnlyCopy = describeAffectedBotsDeleteWarning([{ uses_chat: false, uses_vision: false, uses_tasks: true }]);
  assert.ok(tasksOnlyCopy.explanation.includes("fall back to their parent bot's model"));
  assert.ok(!tasksOnlyCopy.explanation.includes("fail closed"));
  assert.ok(tasksOnlyCopy.resetLabel.includes("inherit parent model"));
  assert.ok(!tasksOnlyCopy.resetLabel.includes("Account Default"));

  const mixedCopy = describeAffectedBotsDeleteWarning([
    { uses_chat: true, uses_vision: false, uses_tasks: false },
    { uses_chat: false, uses_vision: false, uses_tasks: true },
  ]);
  assert.ok(mixedCopy.explanation.includes("fail closed") && mixedCopy.explanation.includes("fall back"));
  assert.ok(mixedCopy.resetLabel.includes("Account Default") && mixedCopy.resetLabel.includes("inherit parent"));

  const chatOnlyCopy = describeAffectedBotsDeleteWarning([{ uses_chat: true, uses_vision: false, uses_tasks: false }]);
  assert.ok(chatOnlyCopy.explanation.includes("fail closed"));
  assert.equal(chatOnlyCopy.resetLabel, "Reset affected bot to Account Default");
});

test("isBotChatBlocked follows the server's rule for starting a turn", () => {
  const ready = { user: "u1", llm_ready: true };
  const notReady = { user: "u1", llm_ready: false };
  const pod = { owner_user_id: "u1" };
  const plain = { id: "b", llm_model_id: "" };
  const pinned = { id: "b", llm_model_id: "m1" };
  const llmData = {
    default_llm_model_id: "",
    endpoints: [{ id: "e1", enabled: true }, { id: "e2", enabled: false }],
    models: [
      { id: "m1", endpoint_id: "e1", model_id: "one", enabled: true, supports_tools: true },
      { id: "off", endpoint_id: "e2", model_id: "off", enabled: true, supports_tools: true },
    ],
    granted_models: [],
  };
  const blocked = (bot, ctx) => isBotChatBlocked(bot, { pod, llmData, me: notReady, ...ctx });

  assert.equal(blocked(plain, { me: ready }), false, "a usable default (e.g. imported from env)");
  assert.equal(blocked(plain, { me: null }), false, "/api/me not loaded yet");
  assert.equal(blocked(plain), true, "no default and no model of its own");
  assert.equal(blocked(pinned), false, "the bot's own model needs no default");
  assert.equal(blocked(plain, { pod: { owner_user_id: "u2" } }), false, "another owner's default is not ours to judge");

  const task = (id, extra) => ({ id: "t", kind: "task", llm_model_id: id, ...extra });
  assert.equal(blocked(task(""), { parent: plain }), true, "task inherits a parent on the missing default");
  assert.equal(blocked(task(""), { parent: pinned }), false, "task inherits the parent's own model");
  assert.equal(blocked(task("m1"), { parent: plain }), false, "task with its own usable model");
  assert.equal(blocked(task(""), { parent: { ...plain, task_llm_model_id: "m1" } }), false, "parent's task model");
  assert.equal(blocked(task("off"), { parent: plain }), true, "unusable task model falls back to the parent's default");
  assert.equal(blocked(task("off"), { parent: pinned }), false, "unusable task model falls back to the parent's own model");
  assert.equal(blocked(task("m1", { holds_parent_context: true }), { parent: plain }), true, "task kept on the parent's model");
  // The default is configured but disabled: the task stays on its own model
  // when that is on the default's endpoint.
  const held = task("m1", { holds_parent_context: true });
  const grouped = (g) => ({ ...llmData, default_endpoint_group: g, models: llmData.models.map((m) => ({ ...m, endpoint_group: m.endpoint_id })) });
  assert.equal(blocked(held, { parent: plain, llmData: grouped("e1") }), false, "disabled default on the task model's endpoint");
  assert.equal(blocked(held, { parent: plain, llmData: grouped("e2") }), true, "disabled default on another endpoint");
  assert.equal(blocked(task("m1"), { parent: plain, llmData: null }), false, "models not loaded yet: the server decides");
});
