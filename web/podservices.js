// Ratchet Pod services and views: the pure model behind Webview tiles,
// "Restore views" and the read-only services panel (docs/design.md §4.7, §9).
//
// Loaded by app.js as an ES module (import ... from "/podservices.js"); it
// touches no DOM, no storage and no app state, so it is tested directly with
// node --test (web/podservices.test.mjs, run by internal/ui).
//
// The server answers GET /api/pods/{podID}/services with the full status to
// the Pod's owner (it has `config_path`), and with the live part to any other
// member (the shape of a pod_services event: services' names and states, and
// views' names, titles and modes). A snapshot keeps whichever it got; `full`
// says which. Pids, times, exit codes and restart counts come only in the
// owner's full status, never in an event.

const SERVICE_STATES = new Set(["stopped", "starting", "running", "backoff", "failed", "exited"]);

const str = (v) => (typeof v === "string" ? v : "");
const int = (v) => (Number.isInteger(v) ? v : 0);
const intOrNull = (v) => (Number.isInteger(v) ? v : null);

function normService(s, full) {
  const out = {
    name: str(s.name),
    state: SERVICE_STATES.has(s.state) ? s.state : "stopped",
  };
  if (full) {
    Object.assign(out, {
      pid: int(s.pid),
      startedAt: str(s.started_at),
      lastExitCode: intOrNull(s.last_exit_code),
      restarts: int(s.restarts),
      nextRestartAt: str(s.next_restart_at),
      exitedAt: str(s.exited_at),
      message: str(s.message),
      orphan: s.orphan === true,
      port: int(s.port),
      restart: str(s.restart),
      autostart: s.autostart === true,
      logPath: str(s.log_path),
    });
  }
  return out;
}

function normView(v, full) {
  const out = { name: str(v.name), title: str(v.title), mode: v.mode === "chrome" ? "chrome" : "iframe", service: str(v.service) };
  if (full) Object.assign(out, { port: int(v.port), path: str(v.path) || "/" });
  return out;
}

// A snapshot from a GET body or a pod_services event payload (null when it
// names no Pod).
export function normalizePodServices(raw) {
  if (!raw || typeof raw !== "object" || !str(raw.pod_id)) return null;
  const full = typeof raw.config_path === "string";
  return {
    podId: raw.pod_id,
    full,
    locked: raw.locked === true,
    containerRunning: raw.container_running === true,
    known: raw.config_known === true,
    invalid: raw.config_invalid === true || Boolean(str(raw.config_error)),
    configError: full ? str(raw.config_error) : "",
    configFound: full ? raw.config_found === true : true,
    configLoadedAt: full ? str(raw.config_loaded_at) : "",
    services: (Array.isArray(raw.services) ? raw.services : []).filter((s) => s && str(s.name)).map((s) => normService(s, full)),
    views: (Array.isArray(raw.views) ? raw.views : []).filter((v) => v && str(v.name)).map((v) => normView(v, full)),
  };
}

// The view names of a snapshot that tiles may be made for: none until the
// file has been read, and none while it has errors (the server then reports
// no views; tiles already open say so rather than closing).
export function configuredViewNames(snap) {
  if (!snap || snap.locked || !snap.known || snap.invalid) return [];
  return snap.views.map((v) => v.name);
}

// A pod_services event applied to the snapshot held for its Pod. The event's
// states replace the snapshot's; an owner's snapshot keeps each service's
// definition and each view's port and path while the view is unchanged.
// `refetch` asks for a new GET: there is no snapshot yet, or an owner's
// snapshot can no longer be completed from the event (a service or view
// added, or a view changed). `detailsStale` says an owner's snapshot kept a
// service's pid, times, exit code or restart count across a change of its
// state (the event does not carry them): a GET, which may wait, brings them.
export function applyPodServicesEvent(prev, payload) {
  const ev = normalizePodServices(payload);
  if (!ev) return { snap: prev || null, refetch: false, detailsStale: false };
  if (!prev || prev.podId !== ev.podId || !prev.full) return { snap: ev, refetch: !prev || prev.podId !== ev.podId, detailsStale: false };
  let refetch = ev.invalid !== prev.invalid || ev.known !== prev.known;
  let detailsStale = ev.containerRunning !== prev.containerRunning;
  const prevSvc = new Map(prev.services.map((s) => [s.name, s]));
  const services = ev.services.map((s) => {
    const old = prevSvc.get(s.name);
    if (!old) {
      refetch = true;
      return s;
    }
    if (old.state !== s.state) detailsStale = true;
    return { ...old, state: s.state };
  });
  const prevViews = new Map(prev.views.map((v) => [v.name, v]));
  const views = ev.views.map((v) => {
    const old = prevViews.get(v.name);
    if (!old || old.mode !== v.mode || old.title !== v.title || old.service !== v.service) {
      refetch = true;
      return v;
    }
    return old;
  });
  return {
    snap: { ...prev, containerRunning: ev.containerRunning, known: ev.known, invalid: ev.invalid, configError: ev.invalid ? prev.configError : "", services, views },
    refetch,
    detailsStale,
  };
}

// What a Webview tile for `viewName` shows, from the Pod's snapshot and the
// context: ctx = { podExists, locked, owner (may open previews), canAct
// (editor: may start services and boot the Pod), iframeAllowed, cdpAllowed }.
// Returns { page, view, service, state, action } where page is one of:
//   "no-pod" | "locked" | "loading" | "pod-stopped" | "invalid" | "gone" |
//   "service-down" | "starting" | "not-owner" | "disabled" | "live"
// and action is what its button does: "unlock", "reload" (read the file,
// booting the Pod), "start-service", or "" (none, or not allowed).
export function webviewPage(snap, viewName, ctx = {}) {
  const out = (page, extra = {}) => ({ page, view: null, service: "", state: "", action: "", ...extra });
  if (!ctx.podExists) return out("no-pod");
  if (ctx.locked || (snap && snap.locked)) return out("locked", { action: "unlock" });
  if (!snap) return out("loading");
  const act = (a) => (ctx.canAct ? a : "");
  if (!snap.known) return snap.containerRunning ? out("loading") : out("pod-stopped", { action: act("reload") });
  if (snap.invalid) return out("invalid", { action: act("reload") });
  const view = snap.views.find((v) => v.name === viewName) || null;
  if (!view) return out("gone");
  const svc = view.service ? snap.services.find((s) => s.name === view.service) || null : null;
  const base = { view, service: view.service, state: svc ? svc.state : "" };
  if (!snap.containerRunning) return out("pod-stopped", { ...base, action: act(view.service ? "start-service" : "reload") });
  if (view.service) {
    const st = svc ? svc.state : "stopped";
    if (st === "starting") return out("starting", base);
    if (st !== "running") return out("service-down", { ...base, state: st, action: act("start-service") });
  }
  if (!ctx.owner) return out("not-owner", base);
  // An owner's snapshot from an event alone has no ports yet: a GET follows.
  if (!snap.full) return out("loading", base);
  if ((view.mode === "chrome" && !ctx.cdpAllowed) || (view.mode === "iframe" && !ctx.iframeAllowed)) return out("disabled", base);
  if (!(view.port >= 1 && view.port <= 65535)) return out("gone", base);
  return out("live", base);
}

// A view's title as shown: its title, else its name.
export function viewTitle(view, fallbackName = "") {
  return (view && (view.title || view.name)) || fallbackName;
}

// What the services panel shows of one service, as text: { state, port,
// restart, lastExit } ("" for what the snapshot does not say). `restart` is
// the policy, with the restart count when there were any.
export function describeService(svc) {
  if (!svc) return { state: "", port: "", restart: "", lastExit: "" };
  const restart = svc.restart ? svc.restart + (svc.restarts > 0 ? ` (${svc.restarts} restart${svc.restarts === 1 ? "" : "s"})` : "") : svc.restarts > 0 ? `${svc.restarts} restart${svc.restarts === 1 ? "" : "s"}` : "";
  const lastExit = Number.isInteger(svc.lastExitCode) ? `code ${svc.lastExitCode}` : "";
  return { state: svc.state || "", port: svc.port > 0 ? String(svc.port) : "", restart, lastExit };
}

// What a GET /api/pods answer does for the Pods whose services are not held
// yet. A running Pod's entry may carry `services_summary`, the live part from
// the server's cache (the shape of a pod_services event): such a Pod takes it
// as its snapshot (`seed`) instead of a GET of its own. A Pod without one (a
// stopped Pod, or nothing cached on the server) is read with GET
// /api/pods/{id}/services as before (`fetch`), unless `skip` says not to (its
// last read failed). Pods already held, and locked Pods, are left alone: a
// held snapshot (an owner's full one) is kept up to date by events.
// opts = { isLocked(pod), held(id), skip(id) }.
export function planPodServicesFromList(pods, opts = {}) {
  const isLocked = opts.isLocked || (() => false);
  const held = opts.held || (() => false);
  const skip = opts.skip || (() => false);
  const seed = [];
  const fetch = [];
  for (const p of Array.isArray(pods) ? pods : []) {
    if (!p || !str(p.id) || isLocked(p) || held(p.id)) continue;
    const snap = normalizePodServices(p.services_summary);
    if (snap && snap.podId === p.id && !snap.full && !snap.locked && snap.containerRunning) seed.push(snap);
    else if (!skip(p.id)) fetch.push(p.id);
  }
  return { seed, fetch };
}

// Whether a Pod's owner should read its full status (GET) for a snapshot
// held: one from a summary or an event has no views' ports and paths, which
// the owner's Webview tiles need to show a view.
export function ownerNeedsFullServices(snap, owner) {
  return Boolean(owner && snap && !snap.full && !snap.locked);
}

// The view a shader_view tool step declared, from its result text (the tool
// writes "View: <name>" on a line of its own), or "" when there is none (a
// failed call, a removal, or a step still running).
export function shaderViewStepView(toolName, resultText, status = "done") {
  if (toolName !== "shader_view" || status !== "done") return "";
  const m = /^View: ([a-z0-9][a-z0-9_-]{0,31})$/m.exec(str(resultText));
  return m ? m[1] : "";
}
