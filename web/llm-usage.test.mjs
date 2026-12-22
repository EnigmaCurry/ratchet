import test from "node:test";
import assert from "node:assert/strict";
import {
  formatTokenCount,
  formatCachedTokens,
  formatDurationMS,
  formatUsagePurpose,
  normalizeUsageRange,
  renderAccountLLMUsageHTML,
} from "./llm-usage.js";

test("formatters handle exact, estimated, unknown cached vs zero cached, and durations", () => {
  assert.equal(formatTokenCount(12345, false), "12,345");
  assert.equal(formatTokenCount(12345, true), "~12,345");
  assert.equal(formatCachedTokens(null), "—");
  assert.equal(formatCachedTokens(undefined), "—");
  assert.equal(formatCachedTokens(0), "0");
  assert.equal(formatCachedTokens(900), "900");
  assert.equal(formatDurationMS(450), "450ms");
  assert.equal(formatDurationMS(1500), "1.5s");
  assert.equal(formatDurationMS(125000), "2m 5s");
  assert.equal(formatUsagePurpose("task_title"), "Task title");
  assert.equal(formatUsagePurpose("tts_text"), "TTS summary");
  assert.equal(normalizeUsageRange("month"), "month");
  assert.equal(normalizeUsageRange("bogus"), "30d");
});

test("renderAccountLLMUsageHTML renders empty state cleanly", () => {
  const html = renderAccountLLMUsageHTML({
    range: "7d",
    from: "2026-12-16",
    to: "2026-12-22",
    totals: { calls: 0 },
    by_model: [],
    by_bot: [],
    by_purpose: [],
    by_day: [],
  });
  assert.match(html, /No recorded model calls in this range yet/);
  assert.match(html, /2026-12-16 to 2026-12-22 UTC/);
});

test("renderAccountLLMUsageHTML renders tables, estimated badges, deleted/locked states, and escapes HTML", () => {
  const html = renderAccountLLMUsageHTML({
    range: "30d",
    from: "2026-11-23",
    to: "2026-12-22",
    totals: {
      calls: 3,
      estimated_calls: 1,
      prompt_tokens: 1500,
      completion_tokens: 300,
      total_tokens: 1800,
      cached_prompt_tokens: 600,
      cached_reported_calls: 1,
      duration_ms: 2400,
    },
    by_model: [
      {
        llm_model_id: "m1",
        model_label: "Shared <Qwen>",
        shared: true,
        shared_by: "@admin",
        calls: 2,
        estimated_calls: 0,
        prompt_tokens: 1000,
        completion_tokens: 200,
        total_tokens: 1200,
        cached_prompt_tokens: 600,
        duration_ms: 1800,
      },
      {
        llm_model_id: "m2",
        model_label: "unavailable model",
        shared: true,
        unavailable: true,
        calls: 1,
        estimated_calls: 0,
        prompt_tokens: 200,
        completion_tokens: 50,
        total_tokens: 250,
        cached_prompt_tokens: null,
        duration_ms: 250,
      },
      {
        llm_model_id: "m3",
        model_label: "deleted model",
        deleted: true,
        calls: 1,
        estimated_calls: 1,
        prompt_tokens: 500,
        completion_tokens: 100,
        total_tokens: 600,
        cached_prompt_tokens: null,
        duration_ms: 600,
      },
    ],
    by_bot: [
      {
        bot_id: "b1",
        bot_name: "Coder",
        pod_slug: "dev",
        calls: 2,
        estimated_calls: 0,
        prompt_tokens: 1000,
        completion_tokens: 200,
        total_tokens: 1200,
        cached_prompt_tokens: 600,
        duration_ms: 1800,
      },
      {
        bot_id: "b2",
        bot_name: "encrypted bot (locked)",
        encrypted_locked: true,
        calls: 1,
        estimated_calls: 1,
        prompt_tokens: 500,
        completion_tokens: 100,
        total_tokens: 600,
        cached_prompt_tokens: null,
        duration_ms: 600,
      },
    ],
    by_purpose: [
      { purpose: "turn", calls: 2, estimated_calls: 0, prompt_tokens: 1000, completion_tokens: 200, total_tokens: 1200, cached_prompt_tokens: 600, duration_ms: 1800 },
      { purpose: "compaction", calls: 1, estimated_calls: 1, prompt_tokens: 500, completion_tokens: 100, total_tokens: 600, cached_prompt_tokens: null, duration_ms: 600 },
    ],
    by_day: [
      { day: "2026-12-22", calls: 3, estimated_calls: 1, prompt_tokens: 1500, completion_tokens: 300, total_tokens: 1800, cached_prompt_tokens: 600, duration_ms: 2400 },
    ],
  });

  assert.match(html, /Shared &lt;Qwen&gt;/);
  assert.doesNotMatch(html, /<Qwen>/);
  assert.match(html, /@admin/);
  assert.match(html, /unavailable model/);
  assert.match(html, /Unavailable/);
  assert.match(html, /deleted model/);
  assert.match(html, /Deleted/);
  assert.match(html, /encrypted bot \(locked\)/);
  assert.match(html, /llm-usage-est-badge/);
  assert.match(html, /~600/);
  assert.match(html, /~1,800/);
  assert.match(html, />—</);
  assert.match(html, /By Model/);
  assert.match(html, /By Bot/);
  assert.match(html, /By Purpose/);
  assert.match(html, /By Day \(UTC\)/);
});
