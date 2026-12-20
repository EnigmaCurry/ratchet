// Pod sandbox image: who may choose it and what the UI shows (backlog #66).
//
// Only admins may set a Pod's custom sandbox image. A custom image no admin
// set or approved is "quarantined": the Pod refuses to start until an admin
// approves the image or the owner resets the Pod to the server default.
// The server reports the state as pod.sandbox_image_status
// ("default" | "approved" | "quarantined"); "" in pod.sandbox_image means the
// server default (RATCHET_SANDBOX_IMAGE).

const ESC = { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" };
const esc = (s) => String(s ?? "").replace(/[&<>"']/g, (c) => ESC[c]);

export const SANDBOX_IMAGE_STATUS = Object.freeze({
  DEFAULT: "default",
  APPROVED: "approved",
  QUARANTINED: "quarantined",
});

export const SANDBOX_IMAGE_AWAITING = "Custom image awaiting admin approval";

// sandboxImageView decides what a Pod's settings show for its image.
//   pod:   the Pod JSON (sandbox_image, sandbox_image_status, member_role)
//   admin: the signed-in user is an active admin
//   isNew: the Pod is being created
export function sandboxImageView(pod, { admin = false, isNew = false } = {}) {
  const p = pod || {};
  const image = String(p.sandbox_image || "").trim();
  let status = String(p.sandbox_image_status || "").trim();
  if (!status) status = image ? SANDBOX_IMAGE_STATUS.APPROVED : SANDBOX_IMAGE_STATUS.DEFAULT;
  if (!image) status = SANDBOX_IMAGE_STATUS.DEFAULT;
  const owner = isNew || p.member_role === "owner" || !p.member_role;
  const custom = status !== SANDBOX_IMAGE_STATUS.DEFAULT;
  return {
    image,
    status,
    custom,
    quarantined: status === SANDBOX_IMAGE_STATUS.QUARANTINED,
    editable: !!admin,
    showApprove: !!admin && !isNew && status === SANDBOX_IMAGE_STATUS.QUARANTINED,
    showReset: !isNew && owner && custom,
  };
}

// sandboxImageRequestValue is what a Pod form sends as sandbox_image.
// Non-admins send "" (keep the image as it is: the server refuses any change
// from them). An admin who empties the field on an existing Pod resets it to
// the server default.
export function sandboxImageRequestValue(raw, { admin = false, isNew = false } = {}) {
  if (!admin) return "";
  const v = String(raw || "").trim();
  if (v === "" && !isNew) return "default";
  return v;
}

// renderSandboxImageField returns the Runtime tab's image field. field is the
// app's field(label, inputHTML, hint) helper.
export function renderSandboxImageField(pod, opts, field) {
  const v = sandboxImageView(pod, opts);
  const podId = esc((pod && pod.id) || "");
  let input;
  let hint;
  if (v.editable) {
    input = `<input type="text" name="sandbox_image" data-sandbox-image-input="admin" value="${esc(v.image)}" placeholder="Server default">`;
    hint = "Admins only · blank = the server default image (RATCHET_SANDBOX_IMAGE)";
  } else {
    input = `<input type="text" data-sandbox-image-input="readonly" value="${esc(v.image || "Server default")}" readonly disabled>`;
    hint = "Only an admin can choose a sandbox image.";
  }
  const actions = [];
  if (v.showApprove) {
    actions.push(`<button type="button" class="btn small primary" data-action="approve-pod-sandbox-image" data-pod-id="${podId}" data-image="${esc(v.image)}">Approve image</button>`);
  }
  if (v.showReset) {
    actions.push(`<button type="button" class="btn small" data-action="reset-pod-sandbox-image" data-pod-id="${podId}">Reset to default</button>`);
  }
  const banner = v.quarantined
    ? `<div class="sandbox-image-quarantine small" data-sandbox-image-status="quarantined" role="status">⚠ <b>${esc(SANDBOX_IMAGE_AWAITING)}.</b> This Pod will not start until an admin approves <code>${esc(v.image)}</code> or it is reset to the server default.</div>`
    : "";
  const actionsHTML = actions.length ? `<div class="sandbox-image-actions" style="display:flex; gap:6px; margin-top:6px">${actions.join("")}</div>` : "";
  return `<div class="sandbox-image-block" data-sandbox-image-status="${esc(v.status)}">${field("Sandbox image", input + banner + actionsHTML, hint)}</div>`;
}

// adminSandboxImagesHTML renders the admin list of Pods with a custom image
// (GET /api/admin/sandbox-images), quarantined first.
export function adminSandboxImagesHTML(res) {
  const pods = Array.isArray(res && res.pods) ? res.pods : [];
  const operator = String((res && res.operator_image) || "");
  const head = `<div class="muted small" style="margin-bottom:10px">Only admins may choose a Pod's sandbox image. Server default: <code>${esc(operator)}</code>. A custom image set by a non-admin is quarantined: its Pod will not start until you approve it or it is reset to the default.</div>`;
  if (!pods.length) return `${head}<div class="muted small">No Pod uses a custom sandbox image.</div>`;
  const rows = pods
    .map((p) => {
      const quarantined = p.status === SANDBOX_IMAGE_STATUS.QUARANTINED;
      const badge = quarantined
        ? `<span class="badge role-disabled" data-sandbox-image-status="quarantined">Awaiting approval</span>`
        : `<span class="badge cred-login" data-sandbox-image-status="approved">Approved</span>`;
      const owner = p.owner_username ? `@${esc(p.owner_username)}` : esc(p.owner_user_id || "(no owner)");
      const by = !quarantined && p.set_by_username ? ` · set by @${esc(p.set_by_username)}` : "";
      const flags = [p.encrypted ? "encrypted" : "", p.privileged ? "privileged" : "", p.extra_packages > 0 ? `${p.extra_packages} extra package${p.extra_packages === 1 ? "" : "s"}` : ""]
        .filter(Boolean)
        .join(" · ");
      const id = esc(p.pod_id);
      return `<div class="list-item" data-sandbox-image-pod="${id}">
        <div class="grow">
          <div class="title">${esc(p.display_name || p.pod_slug)} <span class="muted small">${owner}/${esc(p.pod_slug)}</span> ${badge}</div>
          <div class="sub"><code>${esc(p.sandbox_image)}</code>${by}${flags ? ` · ${esc(flags)}` : ""}</div>
        </div>
        <div style="display:flex; gap:6px; flex-wrap:wrap; justify-content:flex-end">
          ${quarantined ? `<button type="button" class="btn small primary" data-action="approve-pod-sandbox-image" data-pod-id="${id}" data-image="${esc(p.sandbox_image)}">Approve</button>` : ""}
          <button type="button" class="btn small" data-action="admin-reset-pod-sandbox-image" data-pod-id="${id}">Reset to default</button>
        </div>
      </div>`;
    })
    .join("");
  return `${head}<div class="list">${rows}</div>`;
}
