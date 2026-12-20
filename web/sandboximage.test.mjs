// node --test web/sandboximage.test.mjs — admin-only Pod sandbox images (web/sandboximage.js).
import { test } from "node:test";
import assert from "node:assert/strict";
import * as S from "./sandboximage.js";

const field = (label, input, hint) => `<div class="field"><label>${label}</label>${input}${hint ? `<div class="hint">${hint}</div>` : ""}</div>`;
const pod = (over = {}) => ({ id: "p1", slug: "box", member_role: "owner", sandbox_image: "", sandbox_image_status: "default", ...over });

test("a default Pod: admins get an editable field, others a read-only one and no actions", () => {
  const admin = S.renderSandboxImageField(pod(), { admin: true }, field);
  assert.match(admin, /name="sandbox_image"/);
  assert.match(admin, /data-sandbox-image-input="admin"/);
  assert.doesNotMatch(admin, /data-action=/);

  const user = S.renderSandboxImageField(pod(), { admin: false }, field);
  assert.doesNotMatch(user, /name="sandbox_image"/, "a non-admin form must not submit an image");
  assert.match(user, /readonly disabled/);
  assert.match(user, /value="Server default"/);
  assert.match(user, /Only an admin can choose a sandbox image/);
  assert.doesNotMatch(user, /data-action=/);
});

test("a quarantined Pod shows the banner, Approve for admins and Reset for the owner", () => {
  const q = pod({ sandbox_image: "attacker/img:1", sandbox_image_status: "quarantined" });
  const owner = S.renderSandboxImageField(q, { admin: false }, field);
  assert.match(owner, /data-sandbox-image-status="quarantined"/);
  assert.match(owner, /Custom image awaiting admin approval/);
  assert.match(owner, /data-action="reset-pod-sandbox-image"/);
  assert.doesNotMatch(owner, /approve-pod-sandbox-image/, "only admins may approve");

  const admin = S.renderSandboxImageField(q, { admin: true }, field);
  assert.match(admin, /data-action="approve-pod-sandbox-image" data-pod-id="p1" data-image="attacker\/img:1"/);
  assert.match(admin, /data-action="reset-pod-sandbox-image"/);

  // Editors and viewers see the state but neither action.
  const viewer = S.renderSandboxImageField({ ...q, member_role: "viewer" }, { admin: false }, field);
  assert.match(viewer, /awaiting admin approval/);
  assert.doesNotMatch(viewer, /data-action=/);
});

test("an approved custom image has no banner and offers the owner a reset", () => {
  const a = pod({ sandbox_image: "registry.example/tools:2", sandbox_image_status: "approved" });
  const v = S.sandboxImageView(a, { admin: false });
  assert.equal(v.quarantined, false);
  assert.equal(v.showReset, true);
  assert.equal(v.showApprove, false);
  const html = S.renderSandboxImageField(a, { admin: false }, field);
  assert.doesNotMatch(html, /awaiting/);
  assert.match(html, /value="registry.example\/tools:2"/);
});

test("new Pods never show actions; a missing status is read from the image", () => {
  const v = S.sandboxImageView({}, { admin: true, isNew: true });
  assert.equal(v.showReset, false);
  assert.equal(v.showApprove, false);
  assert.equal(S.sandboxImageView({ sandbox_image: "x/y:1" }).status, "approved");
  assert.equal(S.sandboxImageView({ sandbox_image: "", sandbox_image_status: "quarantined" }).status, "default");
});

test("what the form sends: non-admins keep the image, admins clearing it reset to default", () => {
  assert.equal(S.sandboxImageRequestValue("attacker/img:1", { admin: false }), "");
  assert.equal(S.sandboxImageRequestValue("", { admin: true }), "default");
  assert.equal(S.sandboxImageRequestValue("", { admin: true, isNew: true }), "");
  assert.equal(S.sandboxImageRequestValue(" reg/x:1 ", { admin: true }), "reg/x:1");
});

test("the admin list escapes names and orders the actions by state", () => {
  const html = S.adminSandboxImagesHTML({
    operator_image: "ratchet-sandbox:latest",
    pods: [
      { pod_id: "p1", pod_slug: "box", display_name: "<b>x</b>", owner_username: "alice", sandbox_image: "attacker/img:1", status: "quarantined" },
      { pod_id: "p2", pod_slug: "tools", owner_username: "admin", sandbox_image: "reg/x:1", status: "approved", set_by_username: "admin", extra_packages: 2 },
    ],
  });
  assert.doesNotMatch(html, /<b>x<\/b>/);
  assert.match(html, /&lt;b&gt;x&lt;\/b&gt;/);
  assert.match(html, /Awaiting approval/);
  assert.equal((html.match(/data-action="approve-pod-sandbox-image"/g) || []).length, 1);
  assert.equal((html.match(/data-action="admin-reset-pod-sandbox-image"/g) || []).length, 2);
  assert.match(html, /set by @admin/);
  assert.match(html, /2 extra packages/);
  assert.match(S.adminSandboxImagesHTML({ operator_image: "op", pods: [] }), /No Pod uses a custom sandbox image/);
});
