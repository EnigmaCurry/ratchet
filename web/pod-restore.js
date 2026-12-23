// What the page says of a backup being restored into a Pod when the answer to the
// upload does not come. Ratchet goes on without the client; each attempt has an id,
// by which a request the browser sends again counts once, the "pod_import" event of
// its end is known, and the page can ask how it went.

export function newImportId() {
  const b = crypto.getRandomValues(new Uint8Array(16));
  return Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
}

// readImportAnswer reads the end of the upload request. sent: all of the archive
// was uploaded. status is 0 when the connection was lost. It returns {ok, value},
// {error}, or {unknown: true} when Ratchet did not say how it ended but may be at
// work: its own errors are JSON with an "error"; a gateway's (5xx) are not.
export function readImportAnswer({ sent, status, statusText = "", text = "" }) {
  let json = null;
  try {
    json = text ? JSON.parse(text) : null;
  } catch {
    /* not JSON */
  }
  // The browser sent the request again, and the first one is not done.
  if (json && json.state === "running") return { unknown: true };
  if (status >= 200 && status <= 299) return { ok: true, value: json };
  if (json && json.error) return { error: String(json.error) };
  if (sent && (!status || status >= 500)) return { unknown: true };
  if (!status) return { error: "Upload failed — network error." };
  return { error: (json && json.message) || statusText || `Upload failed (${status})` };
}

// createRestoreWatch follows the restores this tab began, also over a reload:
//   showRunning(run), hideRunning(id)  the box "may still be running"
//   showEnd(end, run)                  the box of an end nobody else tells of
//   ask(id)      the server's {state, …}, null when it knows no such import; throws
//                when it cannot be reached
//   load(), save(runs)                 the tab's storage
//   user()       who is signed in, "" while that is not known: a run that another
//                user began before the reload is dropped
// A run is {id, podId, name, user, lost}; lost: no answer will come.
export function createRestoreWatch({ showRunning, hideRunning, showEnd, ask, load, save, user }) {
  const runs = new Map();
  const told = new Set(); // ids of ended imports
  const asking = new Set();
  // What was under way when the page was reloaded has no request any more.
  for (const r of load() || []) if (r && r.id) runs.set(r.id, { ...r, lost: true, saved: true });
  const store = () => save([...runs.values()].map(({ id, podId, name, user }) => ({ id, podId, name, user })));
  const drop = (id) => {
    runs.delete(id);
    store();
  };
  const forget = (id) => {
    told.add(id);
    drop(id);
  };
  const finish = (run, end) => {
    if (runs.get(run.id) !== run) return;
    forget(run.id);
    hideRunning(run.id);
    showEnd(end, run);
  };
  const check = async (run) => {
    if (asking.has(run.id)) return;
    if (run.saved && run.user !== user()) {
      if (user()) drop(run.id); // else asked again when the user is known
      return;
    }
    asking.add(run.id);
    try {
      const now = await ask(run.id);
      if (!now) finish(run, { unknown: true, name: run.name });
      else if (now.state !== "running") finish(run, now);
      else if (runs.get(run.id) === run && !run.shown) {
        run.shown = true;
        showRunning(run);
      }
    } catch {
      /* asked again at the next connection */
    } finally {
      asking.delete(run.id);
    }
  };
  const lost = () => [...runs.values()].filter((r) => r.lost);
  return {
    begin(id, podId, name) {
      runs.set(id, { id, podId, name, user: user(), lost: false });
      store();
    },
    // answered: the page got Ratchet's own answer, or never sent all of it.
    answered: forget,
    // unanswered: the end is shown if it came already, else that it may still run.
    unanswered(id) {
      const run = runs.get(id);
      if (!run) return;
      run.lost = true;
      if (run.end) {
        finish(run, run.end);
        return;
      }
      run.shown = true;
      showRunning(run);
      void check(run); // it can have ended while the event stream was down too
    },
    event(end) {
      if (!end) return;
      const run = runs.get(end.import_id);
      if (run && !run.lost) run.end = end; // the request may still get its answer
      else if (run) finish(run, end);
      else if (end.client_left && !told.has(end.import_id)) {
        if (end.import_id) told.add(end.import_id);
        showEnd(end, null);
      }
    },
    // connected: events can have been missed. Also for when the user is known.
    connected: () => Promise.all(lost().map(check)),
    // podsListed: a Pod that is gone means that its restore has ended.
    podsListed: (ids) => Promise.all(lost().filter((r) => !ids.includes(r.podId)).map(check)),
  };
}

export function restoreRunsText(name) {
  return {
    title: "The restore may still be running",
    lines: [
      `The backup for Pod ${name} was uploaded, but the connection ended before Ratchet answered. It may still be at work on it.`,
      "This page tells you how it ended. If the restore fails, the Pod is removed again.",
    ],
  };
}

// restoreEndText is the box for the end of an import.
export function restoreEndText({ name, restored, removed, error, warnings, unknown }) {
  if (unknown) {
    return {
      title: `It is not known how the restore into Pod ${name} ended`,
      lines: [
        "Ratchet does not know of it: the backup may not have reached Ratchet, or Ratchet was restarted meanwhile.",
        "If the Pod is still there, check its files and bots. If it is empty or something is missing, delete it and restore the backup again into a new Pod.",
      ],
    };
  }
  if (restored) {
    const w = warnings || [];
    const title = `The backup was restored into Pod ${name}`;
    return { title: w.length ? `${title}, with ${w.length === 1 ? "a warning" : `${w.length} warnings`}` : title, lines: w };
  }
  const lines = [error || "unknown error"];
  if (removed) lines.push("The Pod was removed again.");
  return { title: `The backup could not be restored into Pod ${name}`, lines };
}
