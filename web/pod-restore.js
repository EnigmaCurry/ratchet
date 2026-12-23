// What the page says of a backup being restored into a Pod when the answer to the
// upload does not come: Ratchet goes on without the client, and tells the Pod's
// owner in a "pod_import" event how it ended.

// readImportAnswer reads the end of the upload request. sent: all of the archive
// was uploaded. status is 0 when the connection was lost. It returns {ok, value},
// {error}, or {unknown: true} when Ratchet did not answer but may be at work: its
// own errors are JSON with an "error"; a gateway's (5xx) are not.
export function readImportAnswer({ sent, status, statusText = "", text = "" }) {
  let json = null;
  try {
    json = text ? JSON.parse(text) : null;
  } catch {
    /* not JSON */
  }
  if (status >= 200 && status <= 299) return { ok: true, value: json };
  if (json && json.error) return { error: String(json.error) };
  if (sent && (!status || status >= 500)) return { unknown: true };
  if (!status) return { error: "Upload failed — network error." };
  return { error: (json && json.message) || statusText || `Upload failed (${status})` };
}

// createRestoreWatch pairs the uploads of this page with the events, which can come
// before the request ends. show gets the payload of an event nobody else tells of.
export function createRestoreWatch(show) {
  const waiting = new Map(); // Pod id -> null, or the event that came meanwhile
  const lost = new Set();
  return {
    begin(podId) {
      waiting.set(podId, null);
    },
    // answered: the page got Ratchet's own answer, or never sent all of it.
    answered(podId) {
      waiting.delete(podId);
    },
    // unanswered returns whether the restore may still run; if it has ended
    // already, that is shown instead.
    unanswered(podId) {
      const ended = waiting.get(podId);
      waiting.delete(podId);
      if (ended) show(ended);
      else lost.add(podId);
      return !ended;
    },
    event(end) {
      if (!end || !end.pod_id) return;
      if (waiting.has(end.pod_id)) waiting.set(end.pod_id, end);
      else if (lost.delete(end.pod_id) || end.client_left) show(end);
    },
  };
}

export function restoreRunsText(name) {
  return {
    title: "The restore may still be running",
    lines: [
      `The backup for Pod ${name} was uploaded, but the connection ended before Ratchet answered. It may still be at work on it.`,
      "This page tells you when it has finished, as long as it stays open. If the restore fails, the Pod is removed again.",
    ],
  };
}

// restoreEndText is the box for an event.
export function restoreEndText({ name, restored, removed, error, warnings }) {
  if (restored) {
    const w = warnings || [];
    const title = `The backup was restored into Pod ${name}`;
    return { title: w.length ? `${title}, with ${w.length === 1 ? "a warning" : `${w.length} warnings`}` : title, lines: w };
  }
  const lines = [error || "unknown error"];
  if (removed) lines.push("The Pod was removed again.");
  return { title: `The backup could not be restored into Pod ${name}`, lines };
}
