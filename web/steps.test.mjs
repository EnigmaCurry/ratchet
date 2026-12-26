// How the steps of a turn say how they ended. Run by `go test ./internal/ui`.
import { test } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import vm from "node:vm";
import { visibleHTML } from "./bash-approval.js";

const app = fs.readFileSync(new URL("./app.js", import.meta.url), "utf8");
const slice = (from, to) => app.slice(app.indexOf(from), app.indexOf(to, app.indexOf(from)));
const esc = (s) => String(s).replace(/&/g, "&amp;").replace(/</g, "&lt;");
const p = { esc, visibleHTML, renderBotOutputCopyButton: () => "" };
vm.runInNewContext([slice("// stepClass is", "function buildPairedSteps("), slice("function toolIcon(", "const BASH_SUM_COMPOUND_OPENERS"), slice("function renderLiveCmdRowHTML(", "// Renders a single compact"), slice("function stepFailureHTML(", "function activityStepKey(")].join("\n"), p);

// The server's text for a call that the stop of the turn came before.
const NOT_RUN = /StoppedToolResultContent = "(.*)"/.exec(fs.readFileSync(new URL("../internal/model/model.go", import.meta.url), "utf8"))[1];

const entry = (toolName, resultText) => {
  const failure = p.detectToolFailure(toolName, resultText);
  return { kind: "tool", index: 1, toolName, summary: `${toolName} — a`, resultText, failure, status: failure ? "failed" : "done" };
};
const shown = (e) => p.renderPairedStepHeader(e) + p.renderPairedStepBody(e) + p.renderLiveCmdRowHTML(e, "", "");

test("a call that the stop of the turn came before is not run, and did not fail", () => {
  for (const tool of ["write_file", "bash", "read_file"]) {
    const html = shown(entry(tool, NOT_RUN));
    assert.match(html, /class="step-status not-run">— not run</);
    assert.match(html, /turn-live-status not-run/);
    assert.doesNotMatch(html, /✕|\bfailed\b/);
  }
  const orphan = { ...entry("", NOT_RUN), kind: "orphan", text: NOT_RUN };
  assert.match(p.renderPairedStepHeader(orphan), /— not run</);
  assert.doesNotMatch(p.renderPairedStepHeader(orphan) + p.renderPairedStepBody(orphan), /✕|\bfailed\b/);
  for (const text of ["error: no such text", NOT_RUN + " More."]) assert.match(shown(entry("edit_file", text)), /class="step-status failed">✕ failed</);
  assert.match(shown(entry("bash", "exit_code: 1\nboom")), /✕ exit 1</);
  assert.match(shown(entry("write_file", "stopped; the file may have changed")), /class="step-status write-stopped">— stopped</);
});

test("the icon of a step is shown as such, and what is hidden in its text is marked", () => {
  for (const tool of ["write_file", "edit_file", "bash", "read_file"]) {
    const html = p.renderPairedStepHeader(entry(tool, "ok"));
    assert.ok(html.includes(`#1 ${p.toolIcon(tool)} ${tool} — a`), html);
    assert.doesNotMatch(html, /hidden-char/);
  }
  assert.match(p.renderPairedStepHeader({ ...entry("write_file", "ok"), summary: "a\u202Eb<c" }), /a<span class="hidden-char">\\u202E<\/span>b&lt;c/);
});
