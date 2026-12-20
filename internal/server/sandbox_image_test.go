package server_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/ui"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

const testOperatorImage = "ratchet-sandbox:op"

type sandboxImageFixture struct {
	t     *testing.T
	st    *store.SQLiteStore
	sb    *fakeSandbox
	srv   *server.Server
	admin model.User
	alice model.User // non-admin Pod owner
	vera  model.User // viewer on alice's Pod
	eddie model.User // editor on alice's Pod
}

func newSandboxImageFixture(t *testing.T) *sandboxImageFixture {
	t.Helper()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sb := newFakeSandbox()
	hub := actor.NewEventHub()
	cfg := config.Config{
		AuthMode:             "proxy",
		AuthUserHeader:       "X-Forwarded-User",
		DataDir:              filepath.Join(tmp, "data"),
		BlobsDir:             filepath.Join(tmp, "blobs"),
		SandboxImage:         testOperatorImage,
		LLMDefaultModel:      "llm-default",
		DefaultContextTokens: 4096,
	}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Vault:           vault.New(),
		Hub:             hub,
		Logs:            actor.NewLogBuffer(50, hub),
		Actor:           &fakeActor{st: st},
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	ctx := context.Background()
	f := &sandboxImageFixture{t: t, st: st, sb: sb, srv: srv}
	mk := func(id, name, role string) model.User {
		u, err := st.EnsureUser(ctx, id, name, role)
		if err != nil {
			t.Fatalf("EnsureUser %s: %v", name, err)
		}
		return u
	}
	f.admin = mk("u-admin", "admin", model.UserRoleAdmin)
	f.alice = mk("u-alice", "alice", model.UserRoleUser)
	f.vera = mk("u-vera", "vera", model.UserRoleUser)
	f.eddie = mk("u-eddie", "eddie", model.UserRoleUser)
	return f
}

func (f *sandboxImageFixture) do(user, method, path string, body any) *httptest.ResponseRecorder {
	f.t.Helper()
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			f.t.Fatalf("marshal: %v", err)
		}
		rd = strings.NewReader(string(raw))
	}
	req := httptest.NewRequest(method, path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-Forwarded-User", user)
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	return rec
}

func (f *sandboxImageFixture) pod(id string) model.Pod {
	f.t.Helper()
	p, err := f.st.GetPod(context.Background(), id)
	if err != nil {
		f.t.Fatalf("GetPod: %v", err)
	}
	return p
}

func decodePod(t *testing.T, rec *httptest.ResponseRecorder) model.Pod {
	t.Helper()
	var p model.Pod
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("decode pod: %v body=%s", err, rec.Body.String())
	}
	return p
}

func TestCreatePodSandboxImageAdminOnly(t *testing.T) {
	f := newSandboxImageFixture(t)

	// Non-admin naming a custom image: 403 with a clear message, nothing created.
	rec := f.do(f.alice.ID, http.MethodPost, "/api/pods", map[string]any{"slug": "evil", "sandbox_image": "attacker/img:1"})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "only admins may choose a custom sandbox image") {
		t.Fatalf("non-admin custom image: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if pods, _ := f.st.ListPods(context.Background()); len(pods) != 0 {
		t.Fatalf("refused create still stored a Pod: %+v", pods)
	}

	// Non-admin with no image, "default", or the operator image: stored as "".
	for i, img := range []string{"", "default", testOperatorImage} {
		rec = f.do(f.alice.ID, http.MethodPost, "/api/pods", map[string]any{"slug": "ok" + string(rune('a'+i)), "sandbox_image": img})
		if rec.Code != http.StatusCreated {
			t.Fatalf("non-admin create with %q: status=%d body=%s", img, rec.Code, rec.Body.String())
		}
		p := decodePod(t, rec)
		if p.SandboxImage != "" || p.SandboxImageStatus != model.SandboxImageStatusDefault {
			t.Fatalf("non-admin create with %q: image=%q status=%q, want \"\"/default", img, p.SandboxImage, p.SandboxImageStatus)
		}
		if got := f.pod(p.ID); got.SandboxImage != "" || got.SandboxImageSetBy != "" {
			t.Fatalf("stored row = %q/%q, want empty", got.SandboxImage, got.SandboxImageSetBy)
		}
	}

	// The setter is never taken from the request body.
	rec = f.do(f.alice.ID, http.MethodPost, "/api/pods", map[string]any{"slug": "forge", "sandbox_image_set_by": f.admin.ID, "sandbox_image_status": "approved"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("forged setter create: %d %s", rec.Code, rec.Body.String())
	}
	if got := f.pod(decodePod(t, rec).ID); got.SandboxImageSetBy != "" {
		t.Fatalf("set_by taken from request body: %q", got.SandboxImageSetBy)
	}

	// Admin: custom image is stored with the admin as setter; invalid ref is 400.
	rec = f.do(f.admin.ID, http.MethodPost, "/api/pods", map[string]any{"slug": "custom", "sandbox_image": "registry.example/tools:2"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("admin custom image: %d %s", rec.Code, rec.Body.String())
	}
	p := decodePod(t, rec)
	if p.SandboxImageStatus != model.SandboxImageStatusApproved {
		t.Fatalf("admin custom status = %q", p.SandboxImageStatus)
	}
	if got := f.pod(p.ID); got.SandboxImage != "registry.example/tools:2" || got.SandboxImageSetBy != f.admin.ID {
		t.Fatalf("admin custom row = %q/%q", got.SandboxImage, got.SandboxImageSetBy)
	}
	rec = f.do(f.admin.ID, http.MethodPost, "/api/pods", map[string]any{"slug": "bad", "sandbox_image": "bad image\nRUN x"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("admin invalid image: %d %s", rec.Code, rec.Body.String())
	}
}

func TestUpdatePodSandboxImageRoles(t *testing.T) {
	f := newSandboxImageFixture(t)
	ctx := context.Background()
	pod, err := f.st.CreatePod(ctx, model.Pod{OwnerUserID: f.alice.ID, CreatedBy: f.alice.ID, Slug: "box"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	if err := f.st.SetPodMember(ctx, pod.ID, f.vera.ID, model.PodRoleViewer); err != nil {
		t.Fatal(err)
	}
	if err := f.st.SetPodMember(ctx, pod.ID, f.eddie.ID, model.PodRoleEditor); err != nil {
		t.Fatal(err)
	}
	path := "/api/pods/" + pod.ID

	// Owner (non-admin) changing the image: 403, row untouched.
	rec := f.do(f.alice.ID, http.MethodPut, path, map[string]any{"slug": "box", "sandbox_image": "attacker/img:1"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("owner change: %d %s", rec.Code, rec.Body.String())
	}
	if got := f.pod(pod.ID); got.SandboxImage != "" {
		t.Fatalf("refused update stored %q", got.SandboxImage)
	}
	// Viewer and editor cannot update the Pod at all.
	for _, u := range []model.User{f.vera, f.eddie} {
		rec = f.do(u.ID, http.MethodPut, path, map[string]any{"slug": "box", "sandbox_image": "attacker/img:1"})
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusForbidden {
			t.Fatalf("%s update: %d %s", u.Username, rec.Code, rec.Body.String())
		}
		rec = f.do(u.ID, http.MethodPost, path+"/sandbox-image/reset", map[string]any{})
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusForbidden {
			t.Fatalf("%s reset: %d %s", u.Username, rec.Code, rec.Body.String())
		}
	}
	// Owner may save other settings (image omitted or re-sent as is).
	rec = f.do(f.alice.ID, http.MethodPut, path, map[string]any{"slug": "box", "display_name": "Box 2"})
	if rec.Code != http.StatusOK {
		t.Fatalf("owner plain update: %d %s", rec.Code, rec.Body.String())
	}

	// An admin sets a custom image on alice's Pod (admin endpoint; any Pod).
	rec = f.do(f.admin.ID, http.MethodPut, "/api/admin/pods/"+pod.ID+"/sandbox-image", map[string]any{"sandbox_image": "registry.example/tools:2"})
	if rec.Code != http.StatusOK {
		t.Fatalf("admin set: %d %s", rec.Code, rec.Body.String())
	}
	if got := f.pod(pod.ID); got.SandboxImage != "registry.example/tools:2" || got.SandboxImageSetBy != f.admin.ID {
		t.Fatalf("admin set row = %q/%q", got.SandboxImage, got.SandboxImageSetBy)
	}
	// Owner re-sends the current image with other changes: still approved.
	rec = f.do(f.alice.ID, http.MethodPut, path, map[string]any{"slug": "box", "display_name": "Box 3", "sandbox_image": "registry.example/tools:2"})
	if rec.Code != http.StatusOK {
		t.Fatalf("owner re-send: %d %s", rec.Code, rec.Body.String())
	}
	if p := decodePod(t, rec); p.SandboxImageStatus != model.SandboxImageStatusApproved {
		t.Fatalf("owner re-send status = %q", p.SandboxImageStatus)
	}
	if got := f.pod(pod.ID); got.SandboxImageSetBy != f.admin.ID {
		t.Fatalf("re-save dropped approval: %q", got.SandboxImageSetBy)
	}
	// Owner resets to default through PUT "default".
	f.sb.resetPods = nil
	rec = f.do(f.alice.ID, http.MethodPut, path, map[string]any{"slug": "box", "sandbox_image": "default"})
	if rec.Code != http.StatusOK {
		t.Fatalf("owner reset via PUT: %d %s", rec.Code, rec.Body.String())
	}
	if got := f.pod(pod.ID); got.SandboxImage != "" || got.SandboxImageSetBy != "" {
		t.Fatalf("reset row = %q/%q", got.SandboxImage, got.SandboxImageSetBy)
	}
	if len(f.sb.resetPods) == 0 {
		t.Fatalf("image change did not restart the Pod container")
	}

	// Admin non-admin guards on the admin endpoints.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/admin/sandbox-images"},
		{http.MethodPut, "/api/admin/pods/" + pod.ID + "/sandbox-image"},
		{http.MethodPost, "/api/admin/pods/" + pod.ID + "/sandbox-image/approve"},
	} {
		rec = f.do(f.alice.ID, tc.method, tc.path, map[string]any{"sandbox_image": "attacker/img:1"})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("non-admin %s %s: %d %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
}

func TestQuarantinedSandboxImageApproveAndReset(t *testing.T) {
	f := newSandboxImageFixture(t)
	ctx := context.Background()
	// A row as an old install left it: a non-admin's custom image, no setter.
	pod, err := f.st.CreatePod(ctx, model.Pod{OwnerUserID: f.alice.ID, CreatedBy: f.alice.ID, Slug: "legacy", SandboxImage: "attacker/img:1"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}

	rec := f.do(f.alice.ID, http.MethodGet, "/api/pods/"+pod.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get: %d %s", rec.Code, rec.Body.String())
	}
	var got model.PodWithDetails
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.SandboxImageStatus != model.SandboxImageStatusQuarantined || !got.VMStatus.ImageQuarantined {
		t.Fatalf("status = %q vm.image_quarantined=%v", got.SandboxImageStatus, got.VMStatus.ImageQuarantined)
	}
	if strings.Contains(rec.Body.String(), "sandbox_image_set_by") {
		t.Fatalf("setter leaked in JSON: %s", rec.Body.String())
	}

	// The admin list shows it (quarantined first), with owner name.
	rec = f.do(f.admin.ID, http.MethodGet, "/api/admin/sandbox-images", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin list: %d %s", rec.Code, rec.Body.String())
	}
	var list struct {
		OperatorImage string `json:"operator_image"`
		Pods          []struct {
			PodID         string `json:"pod_id"`
			OwnerUsername string `json:"owner_username"`
			SandboxImage  string `json:"sandbox_image"`
			Status        string `json:"status"`
		} `json:"pods"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if list.OperatorImage != testOperatorImage || len(list.Pods) != 1 || list.Pods[0].PodID != pod.ID ||
		list.Pods[0].OwnerUsername != "alice" || list.Pods[0].Status != model.SandboxImageStatusQuarantined {
		t.Fatalf("admin list = %+v", list)
	}

	// Approval must name the image as it stands.
	rec = f.do(f.admin.ID, http.MethodPost, "/api/admin/pods/"+pod.ID+"/sandbox-image/approve", map[string]any{"sandbox_image": "other/img:2"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale approve: %d %s", rec.Code, rec.Body.String())
	}
	rec = f.do(f.admin.ID, http.MethodPost, "/api/admin/pods/"+pod.ID+"/sandbox-image/approve", map[string]any{"sandbox_image": "attacker/img:1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body.String())
	}
	if p := f.pod(pod.ID); p.SandboxImageSetBy != f.admin.ID || p.SandboxImageStatusFor(testOperatorImage) != model.SandboxImageStatusApproved {
		t.Fatalf("approved row set_by=%q", p.SandboxImageSetBy)
	}

	// Approval survives the admin's demotion (point-in-time act).
	demoted, err := f.st.GetUser(ctx, f.admin.ID)
	if err != nil {
		t.Fatal(err)
	}
	demoted.Role = model.UserRoleUser
	if _, err := f.st.UpdateUserAdmin(ctx, demoted); err != nil {
		t.Fatalf("demote: %v", err)
	}
	if p := f.pod(pod.ID); p.SandboxImageStatusFor(testOperatorImage) != model.SandboxImageStatusApproved {
		t.Fatalf("demotion revoked approval")
	}

	// Owner's reset endpoint goes back to the default.
	rec = f.do(f.alice.ID, http.MethodPost, "/api/pods/"+pod.ID+"/sandbox-image/reset", map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("reset: %d %s", rec.Code, rec.Body.String())
	}
	if p := decodePod(t, rec); p.SandboxImage != "" || p.SandboxImageStatus != model.SandboxImageStatusDefault {
		t.Fatalf("reset pod = %q/%q", p.SandboxImage, p.SandboxImageStatus)
	}
}

// A Pod archive never carries the sandbox image: export leaves it out and a
// forged "sandbox_image" in an imported manifest is ignored, so a non-admin
// cannot move an image onto a Pod through import.
func TestPodArchiveDoesNotCarrySandboxImage(t *testing.T) {
	f := newSandboxImageFixture(t)
	ctx := context.Background()
	src, err := f.st.CreatePod(ctx, model.Pod{OwnerUserID: f.alice.ID, CreatedBy: f.alice.ID, Slug: "src", SandboxImage: "registry.example/tools:2", SandboxImageSetBy: f.admin.ID})
	if err != nil {
		t.Fatal(err)
	}
	doRaw := func(method, path string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/x-7z-compressed")
		req.Header.Set("X-Forwarded-User", f.alice.ID)
		rec := httptest.NewRecorder()
		f.srv.ServeHTTP(rec, req)
		return rec
	}
	rec := doRaw(http.MethodGet, "/api/pods/"+src.ID+"/workspace/export", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("export: %d %s", rec.Code, rec.Body.String())
	}
	var files map[string][]byte
	if err := json.Unmarshal(rec.Body.Bytes(), &files); err != nil {
		t.Fatal(err)
	}
	manifest := files["/workspace/.ratchet-pod-archive.json"]
	if len(manifest) == 0 {
		t.Fatal("no manifest in export")
	}
	if strings.Contains(string(manifest), "registry.example/tools") || strings.Contains(string(manifest), "sandbox_image") {
		t.Fatalf("export manifest carries the sandbox image: %s", manifest)
	}
	var raw map[string]any
	if err := json.Unmarshal(manifest, &raw); err != nil {
		t.Fatal(err)
	}
	meta, _ := raw["pod"].(map[string]any)
	meta["sandbox_image"] = "attacker/img:1"
	meta["sandbox_image_set_by"] = f.admin.ID
	forged, _ := json.Marshal(raw)
	archive, _ := json.Marshal(map[string][]byte{"/workspace/.ratchet-pod-archive.json": forged})

	dst, err := f.st.CreatePod(ctx, model.Pod{OwnerUserID: f.alice.ID, CreatedBy: f.alice.ID, Slug: "dst"})
	if err != nil {
		t.Fatal(err)
	}
	rec = doRaw(http.MethodPost, "/api/pods/"+dst.ID+"/workspace/import", archive)
	if rec.Code != http.StatusOK {
		t.Fatalf("import: %d %s", rec.Code, rec.Body.String())
	}
	if got := f.pod(dst.ID); got.SandboxImage != "" || got.SandboxImageSetBy != "" {
		t.Fatalf("import set the sandbox image: %q/%q", got.SandboxImage, got.SandboxImageSetBy)
	}
}

// Resetting a locked encrypted Pod's quarantined image to the default still
// drops its derived extra-packages image (built FROM the quarantined base),
// so it cannot be booted after the Pod is unlocked. Only the restart is
// skipped while locked.
func TestResetLockedPodSandboxImageDropsDerivedImage(t *testing.T) {
	f := newSandboxImageFixture(t)
	ctx := context.Background()
	pod, err := f.st.CreatePod(ctx, model.Pod{
		OwnerUserID: f.alice.ID, CreatedBy: f.alice.ID, Slug: "lockedq",
		SandboxImage: "attacker/img:1", ExtraPackages: []string{"jq"},
		Encrypted: true, AutoLockSeconds: 3600,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		do   func() *httptest.ResponseRecorder
	}{
		{"PUT default", func() *httptest.ResponseRecorder {
			return f.do(f.alice.ID, http.MethodPut, "/api/pods/"+pod.ID, map[string]any{"slug": "lockedq", "sandbox_image": "default"})
		}},
		{"admin set", func() *httptest.ResponseRecorder {
			return f.do(f.admin.ID, http.MethodPut, "/api/admin/pods/"+pod.ID+"/sandbox-image", map[string]any{"sandbox_image": "registry.example/tools:2"})
		}},
	} {
		f.sb.mu.Lock()
		f.sb.buildCalls = nil
		f.sb.mu.Unlock()
		rec := tc.do()
		if rec.Code != http.StatusOK {
			t.Fatalf("%s on locked Pod: %d %s", tc.name, rec.Code, rec.Body.String())
		}
		f.sb.mu.Lock()
		calls := append([]podBuildCall(nil), f.sb.buildCalls...)
		f.sb.mu.Unlock()
		dropped := false
		for _, c := range calls {
			if c.pod.ID == pod.ID && len(c.pkgs) == 0 {
				dropped = true
			}
		}
		if !dropped {
			t.Fatalf("%s on a locked Pod did not drop the derived image (build calls %+v)", tc.name, calls)
		}
	}
}
