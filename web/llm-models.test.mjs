import test from "node:test";
import assert from "node:assert/strict";
import {
  parseModelUnavailableNotice,
  parseHeadersText,
  summarizeModelTestChecks,
  formatContextWindow,
  buildBotModelOptions,
  buildResetBotModelPayload,
} from "./llm-models.js";

test("parseModelUnavailableNotice extracts attributes and inner markdown", () => {
  const raw = `<llm_model_unavailable bot_id="bot-1" model_id="mod-99" purpose="chat">**Selected LLM model unavailable (mod-99)** — deleted.</llm_model_unavailable>`;
  const parsed = parseModelUnavailableNotice(raw);
  assert.deepEqual(parsed, {
    botId: "bot-1",
    modelId: "mod-99",
    purpose: "chat",
    innerMarkdown: "**Selected LLM model unavailable (mod-99)** — deleted.",
  });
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
