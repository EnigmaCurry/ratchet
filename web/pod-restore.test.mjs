import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import { createRestoreWatch, readImportAnswer, restoreEndText, restoreRunsText } from "./pod-restore.js";

const app = fs.readFileSync(new URL("./app.js", import.meta.url), "utf8");

test("an upload that was complete and got no answer from Ratchet is not a failed one", () => {
  const html = "<html><h1>504 Gateway Time-out</h1></html>";
  for (const [end, want] of [
    [{ sent: true, status: 0 }, { unknown: true }],
    [{ sent: true, status: 504, statusText: "Gateway Time-out", text: html }, { unknown: true }],
    [{ sent: true, status: 504, text: '{"message":"The upstream server is timing out"}' }, { unknown: true }],
    [{ sent: true, status: 502, text: "" }, { unknown: true }],
    [{ sent: false, status: 0 }, { error: "Upload failed — network error." }],
    [{ sent: false, status: 502, statusText: "Bad Gateway", text: html }, { error: "Bad Gateway" }],
    [{ sent: true, status: 413, statusText: "Request Entity Too Large", text: html }, { error: "Request Entity Too Large" }],
    [{ sent: true, status: 500, text: '{"error":"no space"}' }, { error: "no space" }],
    [{ sent: true, status: 409, text: '{"error":"pod is being deleted"}' }, { error: "pod is being deleted" }],
    [{ sent: true, status: 418 }, { error: "Upload failed (418)" }],
    [{ sent: true, status: 200, text: '{"warnings":["w"]}' }, { ok: true, value: { warnings: ["w"] } }],
  ]) {
    assert.deepEqual(readImportAnswer(end), want, JSON.stringify(end));
  }
});

test("the end of a restore is told once, and only where the answer did not come", () => {
  const shown = [];
  const w = createRestoreWatch((e) => shown.push(e.pod_id));
  const told = () => shown.splice(0);
  // Answered, before or after the event.
  w.begin("a");
  w.event({ pod_id: "a" });
  w.answered("a");
  w.event({ pod_id: "a" });
  assert.deepEqual(told(), []);
  // The connection was lost and the restore goes on.
  w.begin("b");
  assert.equal(w.unanswered("b"), true);
  w.event({ pod_id: "b" });
  w.event({ pod_id: "b" });
  assert.deepEqual(told(), ["b"]);
  // It had ended already.
  w.begin("c");
  w.event({ pod_id: "c", client_left: true });
  assert.deepEqual(told(), []);
  assert.equal(w.unanswered("c"), false);
  assert.deepEqual(told(), ["c"]);
  // From another page, which is closed.
  w.event({ pod_id: "d", client_left: true });
  w.event({ pod_id: "e" });
  w.event(undefined);
  assert.deepEqual(told(), ["d"]);
});

test("the texts name the Pod, the reason and the removal", () => {
  assert.match(restoreRunsText("box").lines.join(" "), /Pod box .*tells you when it has finished.*fails, the Pod is removed/);
  assert.deepEqual(restoreEndText({ name: "box", restored: true }), { title: "The backup was restored into Pod box", lines: [] });
  assert.match(restoreEndText({ name: "box", restored: true, warnings: ["w"] }).title, /with a warning$/);
  assert.deepEqual(restoreEndText({ name: "box", removed: true, error: "no space" }), {
    title: "The backup could not be restored into Pod box",
    lines: ["no space", "The Pod was removed again."],
  });
  assert.deepEqual(restoreEndText({ name: "box", error: "no space" }).lines, ["no space"]);
});

// The upload function of app.js, with a request that ends as told.
function upload(end) {
  const at = app.indexOf("function uploadWorkspaceArchive7z(");
  const src = app.slice(at, app.indexOf("\n}\n", at) + 2);
  const calls = [];
  class XMLHttpRequest {
    upload = {};
    open() {}
    setRequestHeader() {}
    send() {
      end(this);
    }
  }
  const watch = { begin: () => calls.push("begin"), answered: () => calls.push("answered") };
  const f = new Function("XMLHttpRequest", "readImportAnswer", "restoreWatch", `${src}; return uploadWorkspaceArchive7z;`);
  return { calls, done: f(XMLHttpRequest, readImportAnswer, watch)("p1", "blob") };
}

test("app.js closes the form of a restore that may still run, and keeps it open for a failed one", async () => {
  const lost = upload((x) => {
    x.upload.onload();
    x.status = 0;
    x.onerror();
  });
  assert.deepEqual(await lost.done, { unanswered: true });
  assert.deepEqual(lost.calls, ["begin"]);

  const cut = upload((x) => {
    x.status = 0;
    x.onerror();
  });
  await assert.rejects(cut.done, /network error/);
  assert.deepEqual(cut.calls, ["begin", "answered"]);

  const refused = upload((x) => {
    x.upload.onload();
    Object.assign(x, { status: 400, responseText: '{"error":"bad manifest"}' });
    x.onload();
  });
  await assert.rejects(refused.done, /bad manifest/);

  // savePod goes on after a resolved upload: it closes the form and reads the Pods.
  const save = app.slice(app.indexOf("async function savePod("));
  const order = ["await uploadWorkspaceArchive7z(", "restoredWorkspace = true;", "if (!restoredWorkspace) return;", "closeModal();", "await refreshPods();", "if (restoreUnanswered) {", "restoreWatch.unanswered(created.id)"].map((s) => save.indexOf(s));
  assert.ok(order.every((n, i) => n > (order[i - 1] ?? -1)), String(order));
  assert.match(app, /case "pod_import":\s*restoreWatch\.event\(ev\.payload\);/);
});
