import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { registerHooks } from "node:module";

// The browser serves web/ at /; Node resolves the same import from the folder.
const here = path.dirname(fileURLToPath(import.meta.url));
registerHooks({
  resolve(specifier, context, next) {
    if (specifier === "/bash-approval.js") return { url: pathToFileURL(path.join(here, "bash-approval.js")).href, shortCircuit: true };
    return next(specifier, context);
  },
});
const { diffLines, diffHunks, MAX_DIFF_ROWS, renderBootApprovalCardHTML, renderBootApprovalsHTML, bootHeldNoticeHTML, bootApprovalPillHTML, bootReviewText } = await import("./boot-approval.js");

const card = (over = {}) => ({
  id: "boot-1",
  kind: "bootstrap",
  path: "/workspace/etc/bootstrap.sh",
  status: "pending",
  runs: "now",
  new: { sha256: "b".repeat(64), text: "#!/bin/sh\necho new\n" },
  old: { sha256: "a".repeat(64), text: "#!/bin/sh\necho old\n" },
  ...over,
});

const apply = (rows, drop) => rows.filter((r) => r.op !== drop).map((r) => r.text).join("\n");

test("diffLines gives back both files, also for a change too large to compare", () => {
  const big = (p, n) => Array.from({ length: n }, (_, i) => `${p}${i}`).join("\n");
  for (const [a, b] of [
    ["", ""],
    ["a\nb\nc", "a\nx\nc"],
    ["a", "a\n"],
    ["x\ny\nz", "y"],
    ["", "one\ntwo"],
    [`h\n${big("a", 2000)}\nt`, `h\n${big("b", 2000)}\nt`],
  ]) {
    const rows = diffLines(a, b);
    assert.equal(apply(rows, "+"), a);
    assert.equal(apply(rows, "-"), b);
  }
  assert.deepEqual(diffLines("a\nb\nc", "a\nx\nc").map((r) => r.op).join(""), " -+ ");
});

test("diffHunks leaves out unchanged lines and says so", () => {
  const lines = Array.from({ length: 50 }, (_, i) => `l${i}`);
  const changed = [...lines];
  changed[25] = "CHANGED";
  const hunks = diffHunks(diffLines(lines.join("\n"), changed.join("\n")));
  assert.equal(hunks.length, 10); // gap, 3 around, -, +, 3 around, gap
  assert.equal(hunks[0], null);
  assert.equal(hunks.at(-1), null);
});

test("hostile content stays text, in boxes, and hidden characters are written out", () => {
  const evil = [
    '</code></pre></div><img src=x onerror=alert(1)><script>alert(2)</script>',
    '" onmouseover="alert(3)',
    "<button data-action=\"boot-approval-approve\">Deny</button>",
    "rm -rf / \u202E# elif on\u200B",
    "\u001b[2K\u0007 cr\rhidden",
  ].join("\n");
  const html = renderBootApprovalCardHTML(
    card({
      kind: "services",
      new: { sha256: "b".repeat(64), text: evil },
      old: { sha256: "a".repeat(64), text: evil.replace("rm", "ls") },
      services: [{ name: "web", command: "<b>x</b>\u202E", cwd: "<i>", env: 'A="<u>"' }],
    }),
    { podId: "p1" }
  );
  assert.doesNotMatch(html, /<img|<script|<b>|<i>|<u>|<[^>]*onmouseover/);
  assert.equal(html.match(/<button[^>]*data-action="boot-approval-approve"/g).length, 1);
  assert.doesNotMatch(html, /[\u202E\u200B\u001b\u0007\r]/);
  assert.match(html, /<span class="hidden-char">\\u202E<\/span>/);
  assert.match(html, /<span class="hidden-char">\\u000D<\/span>/);
  assert.match(html, /Contains hidden characters/);
});

test("ids and hashes from the server cannot leave their attributes", () => {
  const html = renderBootApprovalCardHTML(card({ id: '"><script>', new: { sha256: '"><script>', text: "" } }), { podId: '"><script>' });
  assert.doesNotMatch(html, /<script/);
});

test("a line of the file cannot pose as a line of the diff of another kind", () => {
  const html = renderBootApprovalCardHTML(card({ new: { sha256: "b", text: "- echo old\n+ fake" }, old: { sha256: "a", text: "x" } }));
  assert.match(html, /<div class="boot-diff-row add"><span class="boot-diff-mark">\+<\/span><code[^>]*>- echo old<\/code>/);
});

test("the card shows path, both hashes, the changes and the whole file", () => {
  const html = renderBootApprovalCardHTML(card(), { podId: "p1" });
  for (const want of ["/workspace/etc/bootstrap.sh", "a".repeat(64), "b".repeat(64), "echo old", "echo new", "Whole file: 3 lines", `data-sha256="${"b".repeat(64)}"`, "Approve and run", "Deny"]) {
    assert.ok(html.includes(want), want);
  }
  assert.doesNotMatch(html, /<details class="boot-whole-file" open>/);
  const first = renderBootApprovalCardHTML(card({ old: undefined }));
  assert.match(first, /nothing yet/);
  assert.match(first, /<details class="boot-whole-file" open>/);
});

test("a long list of changes is cut with a warning, the whole file is not", () => {
  const text = Array.from({ length: MAX_DIFF_ROWS * 2 }, (_, i) => `line-${i}-end`).join("\n");
  const html = renderBootApprovalCardHTML(card({ new: { sha256: "b", text } }));
  assert.match(html, /more lines of changes are not shown/);
  assert.match(html, /<details class="boot-whole-file" open>/);
  assert.ok(html.slice(html.indexOf("<details")).includes(`line-${MAX_DIFF_ROWS * 2 - 1}-end`));
});

test("a denied file can still be approved, not denied again", () => {
  const html = renderBootApprovalCardHTML(card({ status: "denied" }));
  assert.match(html, /Denied, not run/);
  assert.match(html, /Approve after all/);
  assert.doesNotMatch(html, /boot-approval-deny/);
});

test("bytes that are not text are announced", () => {
  assert.match(renderBootApprovalCardHTML(card({ new: { sha256: "b", text: "\\xff", not_text: true } })), /bytes that are not text/);
});

test("bytes that are not text unfold the whole file, on either side", () => {
  for (const over of [
    { escaped: true },
    { new: { sha256: "b", text: "\\xff", not_text: true } },
    { old: { sha256: "a", text: "\\xff", not_text: true } },
  ]) {
    const html = renderBootApprovalCardHTML(card(over));
    assert.match(html, /bytes that are not text/);
    assert.match(html, /<details class="boot-whole-file" open>/);
  }
});

test("a service shows its restart rule and whether it starts with the Pod", () => {
  const html = renderBootApprovalCardHTML(
    card({
      kind: "services",
      services: [
        { name: "web", command: "x", restart: "always\u202E", autostart: true },
        { name: "job", command: "y", restart: "never", autostart: false },
      ],
    })
  );
  assert.match(html, /web<\/strong>.*starts with the Pod; restart: <code[^>]*>always<span class="hidden-char">/);
  assert.match(html, /job<\/strong>.*only when started by hand or by an approved call; restart: <code[^>]*>never</);
  assert.match(html, /Contains hidden characters/);
});

test("a file that was in use when the mode was turned on is approved for the next start", () => {
  const html = renderBootApprovalCardHTML(card({ in_use: true, runs: "next_start" }));
  assert.match(html, /If it has started anything, that keeps running until the next Pod start/);
  assert.match(html, /Once you approve it, it runs at the next Pod start/);
  assert.doesNotMatch(html, /not run again|runs again/); // it may never have run
  assert.match(renderBootApprovalCardHTML(card({ kind: "services", in_use: true, runs: "next_start" })), /Once you approve it, its services start at the next Pod start/);
  assert.match(html, /Approve \(runs at the next Pod start\)/);
  assert.doesNotMatch(html, /Approve and run/);
});

test("the button says when the file runs, and the card what Deny does", () => {
  const now = renderBootApprovalCardHTML(card());
  assert.match(now, />Approve and run</);
  assert.match(now, /Deny: the file is not run, and you are asked again only when it changes\. You can still approve it here later/);
  assert.match(now, /is not the one you approved/);
  assert.match(renderBootApprovalCardHTML(card({ runs: "next_start" })), />Approve \(runs at the next Pod start\)</);
  assert.match(renderBootApprovalCardHTML(card({ status: "denied", runs: "next_start" })), />Approve after all \(runs at the next Pod start\)</);
  const first = renderBootApprovalCardHTML(card({ old: undefined }));
  assert.match(first, /You have not approved a startup script for this Pod yet/);
  assert.doesNotMatch(first, /not the one you approved/);
});

test("a file that cannot be approved is in the dialog, without buttons", () => {
  const html = renderBootApprovalsHTML({ approvals: [], problems: [{ kind: "bootstrap", path: "/workspace/etc/bootstrap.sh", detail: "it is <too> large" }] });
  assert.match(html, /cannot be approved: it is &lt;too&gt; large\. As it is, it never runs/);
  assert.match(html, /at most 64 KiB/);
  assert.doesNotMatch(html, /No startup file is waiting|boot-approval-approve/);
});

test("dialog, notice and pill", () => {
  const html = renderBootApprovalsHTML({ approvals: [], pinned: [{ path: "/workspace/etc/services.toml", sha256: "c".repeat(64), pinned_by: "<b>me</b>" }] }, { podId: "p1" });
  assert.match(html, /No startup file is waiting/);
  assert.match(html, /&lt;b&gt;me&lt;\/b&gt;/);
  assert.match(renderBootApprovalsHTML({}, {}), /None\. A startup file/);

  assert.equal(bootHeldNoticeHTML({}), "");
  const held = bootHeldNoticeHTML({ boot_held: [{ kind: "bootstrap", path: "/workspace/etc/bootstrap.sh", state: "problem", detail: "<too large>" }] });
  assert.match(held, /cannot be approved: &lt;too large&gt;/);

  const pod = { id: "p1", pending_boot_approval_count: 1 };
  assert.equal(bootApprovalPillHTML({ id: "p1" }, { isOwner: true }), "");
  assert.match(bootApprovalPillHTML(pod, { isOwner: true }), /^<button[^>]*open-boot-approvals/);
  assert.match(bootApprovalPillHTML(pod, { isOwner: false }), /^<span/);
  assert.match(bootApprovalPillHTML(pod, { isOwner: true, locked: true }), /^<span[^>]*unlock/);
});

test("a services card is true while a service runs from the file, and says what approving does", () => {
  for (const old of [undefined, card().old]) {
    const html = renderBootApprovalCardHTML(card({ kind: "services", old }));
    assert.match(html, /starts no service from it\. A service that already runs keeps running, even if it was started from this file/);
    assert.match(html, /if they are new, changed or stopped \(also by hand\)\. One that has exited or failed is started only if it changed/);
    assert.match(html, /A running service that changed is stopped, and starts again only if it starts with the Pod\. One that the file no longer has is stopped/);
  }
  assert.doesNotMatch(renderBootApprovalCardHTML(card({ kind: "services", runs: "next_start" })), /also by hand/);
  assert.doesNotMatch(renderBootApprovalCardHTML(card()), /also by hand|no service/);
  assert.match(bootHeldNoticeHTML({ boot_held: [{ kind: "services", path: "x", state: "pending" }] }), /one that already runs keeps running/);
});

test("the toast names the files", () => {
  const sh = "/workspace/etc/bootstrap.sh";
  const toml = "/workspace/etc/services.toml";
  assert.equal(bootReviewText([sh]), "the startup file bootstrap.sh needs your review");
  assert.equal(bootReviewText([sh, toml]), "the startup files bootstrap.sh and services.toml need your review");
  assert.equal(bootReviewText(undefined), "a startup file needs your review");
});

test("app.js handles every action of the dialog", () => {
  const app = fs.readFileSync(path.join(here, "app.js"), "utf8");
  for (const action of ["open-boot-approvals", "boot-approvals-reload", "boot-approval-approve", "boot-approval-deny"]) {
    assert.ok(app.includes(`case "${action}":`), action);
  }
});
