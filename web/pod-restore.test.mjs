import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import { createRestoreWatch, newImportId, readImportAnswer, restoreEndText, restoreRunsText } from "./pod-restore.js";

const app = fs.readFileSync(new URL("./app.js", import.meta.url), "utf8");

test("an upload that was complete and got no answer from Ratchet is not a failed one", () => {
  const html = "<html><h1>504 Gateway Time-out</h1></html>";
  for (const [end, want] of [
    [{ sent: true, status: 0 }, { unknown: true }],
    [{ sent: true, status: 504, statusText: "Gateway Time-out", text: html }, { unknown: true }],
    [{ sent: true, status: 504, text: '{"message":"The upstream server is timing out"}' }, { unknown: true }],
    [{ sent: true, status: 502, text: "" }, { unknown: true }],
    [{ sent: false, status: 202, text: '{"state":"running","pod_id":"p1"}' }, { unknown: true }],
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

// watched is a watch whose calls are listed; server has the states it can ask for.
function watched(saved = []) {
  const log = [];
  const w = { log, server: {}, saved, user: "u1", told: () => log.splice(0) };
  w.make = () =>
    createRestoreWatch({
      showRunning: (r) => log.push(`running ${r.name}`),
      hideRunning: (id) => log.push(`hide ${id}`),
      showEnd: (e) => log.push(`end ${e.name}${e.unknown ? " unknown" : ""}`),
      ask: async (id) => {
        if (w.down) throw new Error("no connection");
        return w.server[id] || null;
      },
      load: () => w.saved,
      save: (runs) => {
        w.saved = JSON.parse(JSON.stringify(runs));
      },
      user: () => w.user,
    });
  return w;
}
const settle = () => new Promise((r) => setTimeout(r, 0));

test("the end of a restore is told once, and only where the answer did not come", async () => {
  const w = watched();
  const r = w.make();
  // Answered, before or after the event, also when the first of two requests was lost.
  r.begin("a", "p1", "A");
  r.event({ import_id: "a", name: "A" });
  r.answered("a");
  r.event({ import_id: "a", name: "A", client_left: true });
  assert.deepEqual(w.told(), []);
  // Unanswered, and it goes on: the box about that goes when it ends.
  w.server.b = { state: "running" };
  r.begin("b", "p2", "B");
  r.unanswered("b");
  await settle();
  assert.deepEqual(w.told(), ["running B"]);
  r.event({ import_id: "b", name: "B", client_left: true });
  r.event({ import_id: "b", name: "B", client_left: true });
  assert.deepEqual(w.told(), ["hide b", "end B"]);
  // It had ended already.
  r.begin("c", "p3", "C");
  r.event({ import_id: "c", name: "C" });
  r.unanswered("c");
  assert.deepEqual(w.told(), ["hide c", "end C"]);
  // From another page, which is closed; one that is not says nothing here.
  r.event({ import_id: "d", name: "D", client_left: true });
  r.event({ import_id: "e", name: "E" });
  r.event({ name: "F", client_left: true });
  r.event(undefined);
  assert.deepEqual(w.told(), ["end D", "end F"]);
  assert.deepEqual(w.saved, []);
});

test("an end that no event told is asked for", async () => {
  const w = watched();
  const r = w.make();
  // The event stream was down too.
  w.down = true;
  r.begin("a", "p1", "A");
  r.unanswered("a");
  await settle();
  await r.connected();
  assert.deepEqual(w.told(), ["running A"]);
  w.down = false;
  w.server.a = { state: "running" };
  await r.connected();
  assert.deepEqual(w.told(), []); // the box is there, or was closed
  w.server.a = { state: "ended", name: "A" };
  await Promise.all([r.connected(), r.connected()]);
  assert.deepEqual(w.told(), ["hide a", "end A"]);
  // The Pod went from the list.
  w.server.b = { state: "running" };
  r.begin("b", "p2", "B");
  r.unanswered("b");
  await settle();
  w.told();
  w.server.b = { state: "ended", name: "B" };
  await r.podsListed(["p2"]);
  assert.deepEqual(w.told(), []);
  await r.podsListed(["p9"]);
  assert.deepEqual(w.told(), ["hide b", "end B"]);
  // Ratchet was restarted.
  r.begin("c", "p3", "C");
  r.unanswered("c");
  await settle();
  assert.deepEqual(w.told(), ["running C", "hide c", "end C unknown"]);
});

test("a restore is followed over a reload of the page, by the same user", async () => {
  const w = watched();
  w.make().begin("a", "p1", "A");
  w.server.a = { state: "running" };
  let r = w.make();
  await r.connected();
  assert.deepEqual(w.told(), ["running A"]);
  r.event({ import_id: "a", name: "A" });
  assert.deepEqual(w.told(), ["hide a", "end A"]);
  assert.deepEqual(w.saved, []);
  r.begin("b", "p1", "A");
  w.user = "u2";
  await w.make().connected();
  assert.deepEqual(w.told(), []);
  assert.deepEqual(w.saved, []);
});

test("a restore is not forgotten while the page does not know its user yet", async () => {
  const w = watched();
  w.make().begin("a", "p1", "A");
  w.server.a = { state: "running" };
  // The event stream can connect, and the Pods be listed, before /api/me answers.
  w.user = "";
  let r = w.make();
  await r.connected();
  await r.podsListed([]);
  assert.deepEqual(w.told(), []);
  assert.equal(w.saved.length, 1);
  w.user = "u1";
  await r.connected();
  assert.deepEqual(w.told(), ["running A"]);
  // The end can come first too.
  w.user = "";
  r = w.make();
  await r.connected();
  r.event({ import_id: "a", name: "A", client_left: true });
  assert.deepEqual(w.told(), ["hide a", "end A"]);
  // One that this page began needs no user: it is the page's own.
  w.server.b = { state: "ended", name: "B" };
  r.begin("b", "p2", "B");
  r.unanswered("b");
  await settle();
  assert.deepEqual(w.told(), ["running B", "hide b", "end B"]);
});

test("a restore dropped with its user is not one whose end was told", async () => {
  const w = watched();
  w.make().begin("a", "p1", "A");
  w.user = "u2";
  const r = w.make();
  await r.connected();
  assert.deepEqual(w.saved, []);
  r.event({ import_id: "a", name: "A", client_left: true });
  assert.deepEqual(w.told(), ["end A"]);
});

test("app.js looks for restores once the user is known, and lists the Pods when one was removed", () => {
  assert.match(app, /function updateMe\(me\) \{\n  const first = !state\.me;\n  state\.me = me;\n  if \(first && me\) void restoreWatch\.connected\(\);/);
  assert.match(app, /case "pod_import":\n      restoreWatch\.event\(ev\.payload\);\n      if \(ev\.payload && ev\.payload\.removed\) void refreshPods\(\);/);
});

test("an import id is what the server takes, and new each time", () => {
  assert.match(newImportId(), /^[0-9a-f]{32}$/);
  assert.notEqual(newImportId(), newImportId());
});

test("the texts name the Pod, the reason and the removal", () => {
  assert.match(restoreRunsText("box").lines.join(" "), /Pod box .*tells you how it ended.*fails, the Pod is removed/);
  assert.deepEqual(restoreEndText({ name: "box", restored: true }), { title: "The backup was restored into Pod box", lines: [] });
  assert.match(restoreEndText({ name: "box", restored: true, warnings: ["w"] }).title, /with a warning$/);
  assert.deepEqual(restoreEndText({ name: "box", removed: true, error: "no space" }), {
    title: "The backup could not be restored into Pod box",
    lines: ["no space", "The Pod was removed again."],
  });
  assert.match(restoreEndText({ name: "box", unknown: true }).title, /not known .* Pod box ended/);
  assert.match(restoreEndText({ name: "box", unknown: true }).lines.join(" "), /may not have reached Ratchet, or Ratchet was restarted.*is empty.*delete it and restore the backup again/);
  assert.deepEqual(restoreEndText({ name: "box", error: "no space" }).lines, ["no space"]);
});

// The upload function of app.js, with a request that ends as told.
function upload(end) {
  const at = app.indexOf("function uploadWorkspaceArchive7z(");
  const src = app.slice(at, app.indexOf("\n}\n", at) + 2);
  const calls = [];
  class XMLHttpRequest {
    upload = {};
    open(_method, url) {
      calls.push(url);
    }
    setRequestHeader() {}
    send() {
      end(this);
    }
  }
  const watch = { begin: (...a) => calls.push(`begin ${a}`), answered: (id) => calls.push(`answered ${id}`) };
  const f = new Function("XMLHttpRequest", "readImportAnswer", "restoreWatch", `${src}; return uploadWorkspaceArchive7z;`);
  return { calls, done: f(XMLHttpRequest, readImportAnswer, watch)({ id: "p1", slug: "box" }, "blob", "id1") };
}

test("app.js closes the form of a restore that may still run, and keeps it open for a failed one", async () => {
  const progress = (x, loaded) => x.upload.onprogress({ lengthComputable: true, loaded, total: 9 });
  const url = "/api/pods/p1/workspace/import?rollback_on_error=1&import_id=id1";
  // No upload.onload, as in Firefox when the connection drops.
  const lost = upload((x) => {
    progress(x, 4);
    progress(x, 9);
    x.status = 0;
    x.onerror();
  });
  assert.deepEqual(await lost.done, { unanswered: true });
  assert.deepEqual(lost.calls, [url, "begin id1,p1,box"]);

  const cut = upload((x) => {
    progress(x, 4);
    x.status = 0;
    x.onerror();
  });
  await assert.rejects(cut.done, /network error/);
  assert.deepEqual(cut.calls, [url, "begin id1,p1,box", "answered id1"]);

  const refused = upload((x) => {
    progress(x, 9);
    Object.assign(x, { status: 400, responseText: '{"error":"bad manifest"}' });
    x.onload();
  });
  await assert.rejects(refused.done, /bad manifest/);

  // savePod goes on after a resolved upload: it closes the form and reads the Pods.
  const save = app.slice(app.indexOf("async function savePod("));
  const order = ["/api/pods?import_id=${importId}", "await uploadWorkspaceArchive7z(created, archiveBlob, importId,", "restoredWorkspace = true;", "if (!restoredWorkspace) return;", "closeModal();", "await refreshPods();", "if (restoreUnanswered) {", "restoreWatch.unanswered(restoreUnanswered)"].map((s) => save.indexOf(s));
  assert.ok(order.every((n, i) => n > (order[i - 1] ?? -1)), String(order));
  assert.match(app, /function handleSSEConnected\(ev\) \{[^}]*restoreWatch\.connected\(\);/);
  assert.match(app, /case "pod_import":\s*restoreWatch\.event\(ev\.payload\);/);
});

test("closing the form does not open the bot of a Pod that was removed meanwhile", () => {
  const at = app.indexOf("function backRestoreHash(");
  const src = app.slice(at, app.indexOf("\n}\n", at) + 2);
  const run = (hash, selectedBotId, { handled = true, locked = false } = {}) =>
    new Function("initialDeepLinkHandled", "findPodForBot", "isPodLocked", "state", `${src}; return backRestoreHash;`)(
      handled, (id) => (id === "here" ? {} : null), () => locked, { pods: [{}], selectedBotId },
    )(hash);
  assert.equal(run("#/bot/here", "other"), "#/bot/here");
  assert.equal(run("#/bot/gone", "here"), "#/bot/here");
  assert.equal(run("#/bot/gone", null), "");
  assert.equal(run("#/bot/gone", "gone"), "");
  assert.equal(run("#/bot/gone", null, { handled: false }), "#/bot/gone");
  assert.equal(run("#/bot/gone", null, { locked: true }), "#/bot/gone");
  assert.equal(run("", "here"), "");
  assert.match(app, /const targetHash = backRestoreHash\(pendingBackRestoreHash\);/);
});
