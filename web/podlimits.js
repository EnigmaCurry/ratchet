// The hints beside a Pod's CPU and memory limit in its settings.

const KINDS = {
  cpu: { max: "max_pod_cpus", quota: "max_total_cpus", cap: "quota_cpu_cap", unit: "cores", examples: ["0.5, 2", "0.5, 2, 4"] },
  memory: { max: "max_pod_memory_mb", quota: "max_total_memory_mb", cap: "quota_memory_cap_mb", unit: "MB", examples: ["2048 = 2 GiB", "2048 = 2 GiB, 4096 = 4 GiB"] },
};

const isMine = (pod) => !pod || !pod.member_role || pod.member_role === "owner";

// quotaCapText says how the owner's quota caps a running Pod that has no limit of its
// own, or "" if it does not. resource is "cpu" or "memory". The Pod's live status counts,
// if there is one, and else what the server sent with the Pod.
export function quotaCapText(pod, resource) {
  const from = (pod && pod.vm_status) || pod || {};
  const cap = Number(from[KINDS[resource].cap]);
  if (!(cap > 0)) return "";
  const amount = resource === "cpu" ? `${cap} ${cap === 1 ? "CPU" : "CPUs"}` : `${cap} MB`;
  return `No limit set: capped at ${amount} by ${isMine(pod) ? "your" : "its owner's"} quota while running${from.stale ? " (last known: the sandbox does not answer)" : ""}`;
}

// limitRule says what a Pod without a limit gets. me is the answer of /api/me, with the
// operator's maximum for a Pod and the user's own quota; that of another owner is not known.
export function limitRule(pod, me, resource) {
  const kind = KINDS[resource];
  const max = Number(me && me[kind.max]) || 0;
  const example = `(e.g. ${kind.examples[max > 0 ? 0 : 1]})`;
  const most = max > 0 ? `max ${max} ${kind.unit}` : "unlimited";
  if (!isMine(pod)) return `0 or blank = ${most}, or what its owner's quota leaves, if less ${example}`;
  if (!(Number(me && me[kind.quota]) > 0)) return `0 or blank = ${most} ${example}`;
  return `0 or blank = what your quota leaves${max > 0 ? `, at most ${max} ${kind.unit}` : ""} ${example}`;
}

// limitHint is the hint of one limit field: what may be entered, and the cap.
export function limitHint(pod, me, resource) {
  const cap = quotaCapText(pod, resource);
  return cap ? `${limitRule(pod, me, resource)}. ${cap}.` : limitRule(pod, me, resource);
}

// syncLimitHints brings the hints of an open settings dialog up to date. It changes their
// text and nothing else, so what the user types, and the focus, stay as they are.
export function syncLimitHints(root, pods, me) {
  const form = root && root.querySelector('form[data-form="pod"]');
  if (!form) return;
  const id = form.dataset.podId || "";
  const pod = id ? (pods || []).find((p) => p.id === id) : {};
  if (!pod) return;
  for (const el of form.querySelectorAll("[data-limit-hint]")) {
    const text = limitHint(pod, me, el.dataset.limitHint);
    if (el.textContent !== text) el.textContent = text;
  }
}

// stepFor is the step attribute of a number field that shows value. One that is not a
// multiple of step would keep the browser from sending the form, so it gets "any", as does
// one too large for JavaScript to keep: the browser goes by the text in the field, and
// String(2 ** 63) is "9223372036854776000", which is another number.
export function stepFor(value, step) {
  const v = Number(value) || 0;
  return Math.abs(v) <= Number.MAX_SAFE_INTEGER && v % step === 0 ? String(step) : "any";
}
