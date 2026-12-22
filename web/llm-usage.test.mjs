import test from "node:test";
import assert from "node:assert/strict";
import {
  createUsageRequestGuard,
  formatAccountLLMUsageError,
  formatTokenCount,
  formatCachedTokens,
  formatDurationMS,
  formatUsagePurpose,
  formatUsageWindowLabel,
  normalizeUsageRange,
  renderAccountLLMUsageErrorHTML,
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
  assert.equal(formatUsageWindowLabel({ from: "2026-12-01", to: "2026-12-22" }), "2026-12-01 to 2026-12-22 UTC");
  assert.equal(formatUsageWindowLabel({ from: "2026-12-01" }), "From 2026-12-01 UTC");
  assert.equal(formatUsageWindowLabel({}), "All recorded UTC days");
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

test("renderAccountLLMUsageHTML suppresses Shared badge on unavailable rows, keeps badges outside ellipsis with title tooltips, and escapes HTML", () => {
  const longModelName = "Extremely Long Model Display Name That Would Clip Badges Without Flex Wrapping";
  const html = renderAccountLLMUsageHTML({
    range: "30d",
    from: "2026-11-23",
    to: "2026-12-22",
    totals: {
      calls: 4,
      estimated_calls: 2,
      prompt_tokens: 1700,
      completion_tokens: 350,
      total_tokens: 2050,
      cached_prompt_tokens: 600,
      cached_reported_calls: 1,
      duration_ms: 2650,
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
        // Even if a stale/mock payload sets shared:true alongside unavailable:true,
        // the UI must NEVER render a Shared badge on an unavailable row (B1).
        shared: true,
        shared_by: "@admin",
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
        model_label: longModelName,
        calls: 1,
        estimated_calls: 1,
        prompt_tokens: 500,
        completion_tokens: 100,
        total_tokens: 600,
        cached_prompt_tokens: null,
        duration_ms: 600,
      },
      {
        llm_model_id: "m4",
        model_label: "deleted model",
        deleted: true,
        calls: 1,
        estimated_calls: 1,
        prompt_tokens: 100,
        completion_tokens: 20,
        total_tokens: 120,
        cached_prompt_tokens: null,
        duration_ms: 100,
      },
    ],
    by_bot: [
      {
        bot_id: "b1",
        bot_name: "Coder",
        pod_slug: "dev",
        calls: 2,
        estimated_calls: 1,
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
      { day: "2026-12-22", calls: 4, estimated_calls: 2, prompt_tokens: 1700, completion_tokens: 350, total_tokens: 2050, cached_prompt_tokens: 600, duration_ms: 2650 },
    ],
  });

  // HTML escaping & active shared model badge.
  assert.match(html, /Shared &lt;Qwen&gt;/);
  assert.doesNotMatch(html, /<Qwen>/);
  assert.match(html, /@admin/);

  // B1: unavailable model row has Unavailable badge and NO Shared badge.
  const unavailRow = html.match(/<tr>(?:(?!<\/tr>)[\s\S])*?unavailable model(?:(?!<\/tr>)[\s\S])*?<\/tr>/);
  assert.ok(unavailRow, "expected unavailable model table row");
  assert.match(unavailRow[0], /Unavailable/);
  assert.doesNotMatch(unavailRow[0], />Shared</);
  assert.doesNotMatch(unavailRow[0], /@admin/);

  // B2: label text lives in inner span with title tooltip; badges sit in separate sibling span.
  assert.match(html, new RegExp(`<span class="llm-usage-label-text" title="${longModelName}">${longModelName}</span><span class="llm-usage-badges">`));
  assert.match(html, /<span class="llm-usage-label-text" title="dev\/Coder">/);
  assert.match(html, /deleted model/);
  assert.match(html, /Deleted/);
  assert.match(html, /encrypted bot \(locked\)/);
  assert.match(html, /llm-usage-est-badge/);
  assert.match(html, /~600/);
  assert.match(html, /~2,050/);
  assert.match(html, />—</);
  assert.match(html, /By Model/);
  assert.match(html, /By Bot/);
  assert.match(html, /By Purpose/);
  assert.match(html, /By Day \(UTC\)/);
});

test("createUsageRequestGuard blocks late responses/errors after tab switches or newer range requests (B3)", () => {
  const guard = createUsageRequestGuard();
  assert.equal(guard.getTab(), "models");

  // Switch to Usage and start request 1 (e.g. range=30d).
  guard.setTab("usage");
  const req1 = guard.nextRequest();
  assert.equal(guard.isCurrent(req1, "usage"), true);

  // User changes range to 7d -> request 2 starts, invalidating request 1.
  const req2 = guard.nextRequest();
  assert.equal(guard.isCurrent(req1, "usage"), false);
  assert.equal(guard.isCurrent(req2, "usage"), true);

  // User switches back to Models & Endpoints while request 2 is still in flight;
  // when request 2 rejects late, the catch guard must ignore it!
  guard.setTab("models");
  assert.equal(guard.isCurrent(req2, "usage"), false);
  assert.equal(guard.isCurrent(req2, "models"), false);

  const modelsReq = guard.nextRequest();
  assert.equal(guard.isCurrent(modelsReq, "models"), true);
});

test("formatAccountLLMUsageError and renderAccountLLMUsageErrorHTML handle 429, 503, and Retry button", () => {
  const e429 = Object.assign(new Error("raw 429"), { status: 429 });
  const e503 = Object.assign(new Error("raw 503"), { status: 503 });
  assert.match(formatAccountLLMUsageError(e429), /Too many usage requests/);
  assert.match(formatAccountLLMUsageError(e503), /timed out/i);

  const html = renderAccountLLMUsageErrorHTML(e503);
  assert.match(html, /Usage query timed out/);
  assert.match(html, /id="account-llm-usage-retry"/);
  assert.match(html, />Retry</);

  const xssHtml = renderAccountLLMUsageErrorHTML(new Error("<img src=x onerror=1>"));
  assert.doesNotMatch(xssHtml, /<img/);
  assert.match(xssHtml, /&lt;img/);
});
