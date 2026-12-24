// The hints beside a Pod's CPU and memory limit in its settings.

// quotaCapText says how the owner's quota caps a running Pod that has no limit of its
// own, or "" if it does not. resource is "cpu" or "memory". The Pod's live status counts,
// if there is one, and else what the server sent with the Pod.
export function quotaCapText(pod, resource) {
  const from = (pod && pod.vm_status) || pod || {};
  const cap = Number(resource === "cpu" ? from.quota_cpu_cap : from.quota_memory_cap_mb);
  if (!(cap > 0)) return "";
  const amount = resource === "cpu" ? `${cap} ${cap === 1 ? "CPU" : "CPUs"}` : `${cap} MB`;
  return `No limit set: capped at ${amount} by ${pod.member_role && pod.member_role !== "owner" ? "its owner's" : "your"} quota while running`;
}

// limitHint is the hint of one limit field: what may be entered (rule), and the cap.
export function limitHint(rule, pod, resource) {
  const cap = quotaCapText(pod, resource);
  return cap ? `${rule}. ${cap}.` : rule;
}
