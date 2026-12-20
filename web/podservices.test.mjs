// node --test web/podservices.test.mjs — Pod services and views (web/podservices.js).
import { test } from "node:test";
import assert from "node:assert/strict";
import * as S from "./podservices.js";

const full = (over = {}) => ({
  pod_id: "p1",
  container_running: true,
  config_path: "/workspace/etc/services.toml",
  config_found: true,
  config_known: true,
  services: [
    { name: "web", state: "running", pid: 7, restarts: 0, port: 8000, restart: "on-failure", autostart: true, message: "ok", log_path: "/workspace/var/log/services/web.log" },
    { name: "job", state: "exited", last_exit_code: 1, restarts: 2, port: 0, restart: "no" },
  ],
  views: [
    { name: "site", service: "web", port: 8000, path: "/app", mode: "iframe", title: "Site" },
    { name: "docs", port: 9000, path: "/", mode: "chrome" },
  ],
  ...over,
});
const live = (over = {}) => ({
  pod_id: "p1",
  container_running: true,
  config_known: true,
  services: [{ name: "web", state: "running" }, { name: "job", state: "exited" }],
  views: [{ name: "site", service: "web", mode: "iframe", title: "Site" }, { name: "docs", mode: "chrome" }],
  ...over,
});
const ownerCtx = { podExists: true, locked: false, owner: true, canAct: true, iframeAllowed: true, cdpAllowed: true };

test("a full and a live body normalize to snapshots that say which they are", () => {
  const f = S.normalizePodServices(full());
  assert.equal(f.full, true);
  assert.deepEqual(f.views[0], { name: "site", title: "Site", mode: "iframe", service: "web", port: 8000, path: "/app" });
  assert.equal(f.services[0].port, 8000);
  assert.equal(f.services[1].lastExitCode, 1);
  const l = S.normalizePodServices(live());
  assert.equal(l.full, false);
  assert.equal(l.views[0].port, undefined);
  assert.equal(l.services[0].port, undefined);
  // A live body never yields owner details, even if one were sent.
  const leaky = S.normalizePodServices(live({ services: [{ name: "web", state: "exited", pid: 9, restarts: 4, last_exit_code: 3, started_at: "x", next_restart_at: "y" }] }));
  assert.deepEqual(leaky.services[0], { name: "web", state: "exited" });
  assert.equal(S.normalizePodServices({}), null);
  assert.equal(S.normalizePodServices(live({ services: [{ name: "x", state: "weird" }] })).services[0].state, "stopped");
});

test("configured view names need a read, valid, unlocked file", () => {
  assert.deepEqual(S.configuredViewNames(S.normalizePodServices(full())), ["site", "docs"]);
  assert.deepEqual(S.configuredViewNames(S.normalizePodServices(live({ config_known: false }))), []);
  assert.deepEqual(S.configuredViewNames(S.normalizePodServices(live({ config_invalid: true }))), []);
  assert.deepEqual(S.configuredViewNames(S.normalizePodServices(full({ config_error: "line 1: bad" }))), []);
  assert.deepEqual(S.configuredViewNames(S.normalizePodServices(live({ locked: true }))), []);
  assert.deepEqual(S.configuredViewNames(null), []);
});

test("an event updates states and keeps an owner's definitions while views are unchanged", () => {
  const prev = S.normalizePodServices(full());
  const ev = live({ services: [{ name: "web", state: "backoff" }, { name: "job", state: "exited" }] });
  const { snap, refetch, detailsStale } = S.applyPodServicesEvent(prev, ev);
  assert.equal(refetch, false);
  assert.equal(detailsStale, true);
  assert.equal(snap.full, true);
  assert.equal(snap.services[0].state, "backoff");
  assert.equal(snap.services[0].port, 8000);
  assert.equal(snap.services[0].pid, 7);
  assert.equal(snap.services[1].lastExitCode, 1);
  assert.equal(snap.views[0].path, "/app");
  // The same states again (a view removed, say) leave the details as they are.
  const same = S.applyPodServicesEvent(prev, live({ services: [{ name: "web", state: "running" }, { name: "job", state: "exited" }] }));
  assert.equal(same.detailsStale, false);
  assert.equal(S.applyPodServicesEvent(prev, live({ container_running: false })).detailsStale, true);
  // A member's snapshot has no details to go stale.
  assert.equal(S.applyPodServicesEvent(S.normalizePodServices(live()), live({ services: [{ name: "web", state: "failed" }] })).detailsStale, false);
});

test("an event an owner's snapshot cannot complete asks for a refetch", () => {
  const prev = S.normalizePodServices(full());
  const cases = [
    live({ views: [{ name: "site", service: "web", mode: "chrome", title: "Site" }, { name: "docs", mode: "chrome" }] }),
    live({ views: [{ name: "site", service: "web", mode: "iframe", title: "New" }, { name: "docs", mode: "chrome" }] }),
    live({ views: [{ name: "site", service: "web", mode: "iframe", title: "Site" }, { name: "docs", mode: "chrome" }, { name: "api", mode: "iframe" }] }),
    live({ services: [{ name: "web", state: "running" }, { name: "job", state: "exited" }, { name: "new", state: "running" }] }),
    live({ config_invalid: true, views: [] }),
  ];
  for (const ev of cases) assert.equal(S.applyPodServicesEvent(prev, ev).refetch, true, JSON.stringify(ev));
  // A view removed needs nothing more.
  const fewer = S.applyPodServicesEvent(prev, live({ views: [{ name: "site", service: "web", mode: "iframe", title: "Site" }] }));
  assert.equal(fewer.refetch, false);
  assert.deepEqual(fewer.snap.views.map((v) => v.name), ["site"]);
  // No snapshot yet: take the event and fetch.
  const first = S.applyPodServicesEvent(null, live());
  assert.equal(first.refetch, true);
  assert.equal(first.snap.full, false);
  // A non-owner's snapshot is replaced by the event.
  assert.equal(S.applyPodServicesEvent(S.normalizePodServices(live()), live({ container_running: false })).snap.containerRunning, false);
  assert.equal(S.applyPodServicesEvent(prev, {}).snap, prev);
});

test("webview pages: Pod, lock, read state and file errors come first", () => {
  const f = S.normalizePodServices(full());
  assert.equal(S.webviewPage(f, "site", { ...ownerCtx, podExists: false }).page, "no-pod");
  assert.deepEqual([S.webviewPage(f, "site", { ...ownerCtx, locked: true }).page, S.webviewPage(f, "site", { ...ownerCtx, locked: true }).action], ["locked", "unlock"]);
  assert.equal(S.webviewPage(null, "site", ownerCtx).page, "loading");
  const unread = S.normalizePodServices(live({ config_known: false, container_running: false, views: [] }));
  assert.deepEqual([S.webviewPage(unread, "site", ownerCtx).page, S.webviewPage(unread, "site", ownerCtx).action], ["pod-stopped", "reload"]);
  assert.equal(S.webviewPage(S.normalizePodServices(live({ config_known: false, views: [] })), "site", ownerCtx).page, "loading");
  const bad = S.normalizePodServices(full({ config_error: "line 3: bad", views: [] }));
  assert.deepEqual([S.webviewPage(bad, "site", ownerCtx).page, S.webviewPage(bad, "site", ownerCtx).action], ["invalid", "reload"]);
  assert.equal(S.webviewPage(bad, "site", { ...ownerCtx, canAct: false }).action, "");
  assert.equal(S.webviewPage(f, "nope", ownerCtx).page, "gone");
});

test("webview pages: a stopped Pod or service offers Start to editors only", () => {
  const asleep = S.normalizePodServices(full({ container_running: false, services: [{ name: "web", state: "stopped" }] }));
  assert.deepEqual([S.webviewPage(asleep, "site", ownerCtx).page, S.webviewPage(asleep, "site", ownerCtx).action], ["pod-stopped", "start-service"]);
  assert.deepEqual([S.webviewPage(asleep, "docs", ownerCtx).page, S.webviewPage(asleep, "docs", ownerCtx).action], ["pod-stopped", "reload"]);
  for (const st of ["stopped", "exited", "failed", "backoff"]) {
    const snap = S.normalizePodServices(full({ services: [{ name: "web", state: st }] }));
    const pg = S.webviewPage(snap, "site", ownerCtx);
    assert.deepEqual([pg.page, pg.state, pg.action], ["service-down", st, "start-service"], st);
    assert.equal(S.webviewPage(snap, "site", { ...ownerCtx, owner: false, canAct: false }).action, "");
  }
  const starting = S.normalizePodServices(full({ services: [{ name: "web", state: "starting" }] }));
  assert.equal(S.webviewPage(starting, "site", ownerCtx).page, "starting");
  // A declared service missing from the states counts as stopped.
  assert.equal(S.webviewPage(S.normalizePodServices(full({ services: [] })), "site", ownerCtx).page, "service-down");
});

test("webview pages: only the owner opens a running view, in a mode the server has", () => {
  const f = S.normalizePodServices(full());
  const ok = S.webviewPage(f, "site", ownerCtx);
  assert.equal(ok.page, "live");
  assert.equal(ok.view.port, 8000);
  assert.equal(S.webviewPage(f, "docs", ownerCtx).page, "live");
  const l = S.normalizePodServices(live());
  assert.equal(S.webviewPage(l, "site", { ...ownerCtx, owner: false, canAct: true }).page, "not-owner");
  assert.equal(S.webviewPage(l, "site", ownerCtx).page, "loading", "an owner's live-only snapshot waits for the GET");
  assert.equal(S.webviewPage(f, "site", { ...ownerCtx, iframeAllowed: false }).page, "disabled");
  assert.equal(S.webviewPage(f, "docs", { ...ownerCtx, cdpAllowed: false }).page, "disabled");
  assert.equal(S.webviewPage(f, "docs", { ...ownerCtx, iframeAllowed: false }).page, "live");
});

test("a view's title falls back to its name", () => {
  assert.equal(S.viewTitle({ name: "site", title: "Site" }), "Site");
  assert.equal(S.viewTitle({ name: "site", title: "" }), "site");
  assert.equal(S.viewTitle(null, "x"), "x");
});

test("a service is described for the panel", () => {
  const d = S.describeService({ state: "running", port: 8000, restart: "on-failure", restarts: 2, lastExitCode: 1 });
  assert.deepEqual(d, { state: "running", port: "8000", restart: "on-failure (2 restarts)", lastExit: "code 1" });
  assert.equal(S.describeService({ state: "exited", port: 0, restart: "never", restarts: 1, lastExitCode: 0 }).restart, "never (1 restart)");
  assert.equal(S.describeService({ state: "exited", port: 0, restart: "", restarts: 1, lastExitCode: 0 }).restart, "1 restart");
  assert.equal(S.describeService({ state: "exited", port: 0, restart: "", restarts: 0, lastExitCode: 0 }).lastExit, "code 0");
  assert.equal(S.describeService({ state: "failed", lastExitCode: 137 }).lastExit, "code 137");
  assert.deepEqual(S.describeService({ state: "stopped", lastExitCode: null }), { state: "stopped", port: "", restart: "", lastExit: "" });
  assert.deepEqual(S.describeService(null), { state: "", port: "", restart: "", lastExit: "" });
});

// GET /api/pods: a running Pod's services_summary (the live part) is taken as
// its snapshot without a GET of its own; a Pod without one is read with GET.
test("planPodServicesFromList seeds from services_summary and falls back to GET", () => {
  const summary = (id, over = {}) => ({
    pod_id: id,
    container_running: true,
    config_known: true,
    services: [{ name: "web", state: "running" }],
    views: [{ name: "site", title: "Site", mode: "iframe", service: "web" }],
    ...over,
  });
  const pods = [
    { id: "a", services_summary: summary("a") }, // seeded, no GET
    { id: "b" }, // no summary (stopped, or nothing cached): GET
    { id: "c", services_summary: summary("c"), locked: true }, // locked: neither
    { id: "d", services_summary: summary("d") }, // already held: neither
    { id: "e" }, // no summary, last read failed: neither
    { id: "f", services_summary: summary("other") }, // names another Pod: GET
    { id: "g", services_summary: summary("g", { container_running: false }) }, // not running: GET
    { id: "h", services_summary: summary("h", { config_path: "/workspace/etc/services.toml" }) }, // a full status is no summary: GET
    { id: "i", services_summary: null }, // GET
  ];
  const { seed, fetch } = S.planPodServicesFromList(pods, {
    isLocked: (p) => p.locked === true,
    held: (id) => id === "d",
    skip: (id) => id === "e",
  });
  assert.deepEqual(seed.map((s) => s.podId), ["a"]);
  assert.deepEqual(fetch, ["b", "f", "g", "h", "i"]);
  const snap = seed[0];
  assert.equal(snap.full, false);
  assert.equal(snap.containerRunning, true);
  assert.deepEqual(S.configuredViewNames(snap), ["site"]);
  assert.deepEqual(snap.services, [{ name: "web", state: "running" }]);
  // A seeded snapshot answers a member's Webview tile without a GET; an
  // owner's needs the full status (ports) only when a tile shows the view.
  assert.equal(S.webviewPage(snap, "site", { podExists: true, owner: false }).page, "not-owner");
  assert.equal(S.webviewPage(snap, "site", { podExists: true, owner: true }).page, "loading");
  assert.equal(S.ownerNeedsFullServices(snap, true), true);
  assert.equal(S.ownerNeedsFullServices(snap, false), false);
  assert.equal(S.ownerNeedsFullServices(S.normalizePodServices(full()), true), false);
  assert.equal(S.ownerNeedsFullServices(null, true), false);
  // No summaries at all (an older server): every unheld Pod is read as before.
  assert.deepEqual(S.planPodServicesFromList([{ id: "x" }, { id: "y" }]).fetch, ["x", "y"]);
  assert.deepEqual(S.planPodServicesFromList(null), { seed: [], fetch: [] });
});

test("shader_view steps name the view their Open button shows", () => {
  const ok = 'Live view "shader-wave" shows /workspace/w.frag ...\nView: shader-wave\nService: ratchet-shader-view (loopback port 47615): running';
  assert.equal(S.shaderViewStepView("shader_view", ok), "shader-wave");
  assert.equal(S.shaderViewStepView("shader_view", ok, "failed"), "");
  assert.equal(S.shaderViewStepView("shader_view", ok, "running"), "");
  assert.equal(S.shaderViewStepView("show_preview", ok), "");
  assert.equal(S.shaderViewStepView("shader_view", 'Removed view "shader-wave" from /workspace/etc/services.toml'), "");
  assert.equal(S.shaderViewStepView("shader_view", "View: Bad Name"), "");
  assert.equal(S.shaderViewStepView("shader_view", "error: View: shader-x is not here"), "", "only a line of its own");
  assert.equal(S.shaderViewStepView("shader_view", null), "");
});
