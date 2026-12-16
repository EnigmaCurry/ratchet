package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/ui"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

type packageBuildStreamFrame struct {
	Type      string   `json:"type"`
	Line      string   `json:"line"`
	Image     string   `json:"image"`
	Packages  []string `json:"packages"`
	Restarted bool     `json:"restarted"`
	Error     string   `json:"error"`
}

func decodeNDJSONFrames(t *testing.T, raw string) []packageBuildStreamFrame {
	t.Helper()
	var frames []packageBuildStreamFrame
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var f packageBuildStreamFrame
		if err := json.Unmarshal([]byte(line), &f); err != nil {
			t.Fatalf("unmarshal NDJSON line %q: %v", line, err)
		}
		frames = append(frames, f)
	}
	return frames
}

func TestPodPackagesBuildEndpointAndUpdatePod(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	vt := vault.New()
	hub := actor.NewEventHub()
	sb := newFakeSandbox()
	sb.buildLogs = []string{
		"Step 1/5 : FROM ratchet-sandbox:latest",
		"Step 4/5 : RUN apt-get update && apt-get install -y --no-install-recommends emacs-nox ffmpeg",
		"Step 5/5 : USER 1000:1000",
	}

	cfg := config.Config{
		AuthMode:             "proxy",
		AuthUserHeader:       "X-Forwarded-User",
		DataDir:              filepath.Join(tmp, "data"),
		BlobsDir:             filepath.Join(tmp, "blobs"),
		SandboxImage:         "ratchet-sandbox:latest",
		LLMDefaultModel:      "llm-default",
		DefaultContextTokens: 4096,
	}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Vault:           vt,
		Hub:             hub,
		Actor:           &fakeActor{st: st},
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})

	ctx := context.Background()
	owner, err := st.EnsureUser(ctx, "u-owner", "owner", model.UserRoleUser)
	if err != nil {
		t.Fatalf("EnsureUser owner: %v", err)
	}
	editor, err := st.EnsureUser(ctx, "u-editor", "editor", model.UserRoleUser)
	if err != nil {
		t.Fatalf("EnsureUser editor: %v", err)
	}
	viewer, err := st.EnsureUser(ctx, "u-viewer", "viewer", model.UserRoleUser)
	if err != nil {
		t.Fatalf("EnsureUser viewer: %v", err)
	}
	outsider, err := st.EnsureUser(ctx, "u-outsider", "outsider", model.UserRoleUser)
	if err != nil {
		t.Fatalf("EnsureUser outsider: %v", err)
	}

	pod, err := st.CreatePod(ctx, model.Pod{
		OwnerUserID:  owner.ID,
		CreatedBy:    owner.ID,
		Slug:         "devbox",
		DisplayName:  "Dev Box",
		SandboxImage: "ratchet-sandbox:latest",
	})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	if err := st.SetPodMember(ctx, pod.ID, editor.ID, model.PodRoleEditor); err != nil {
		t.Fatalf("SetPodMember editor: %v", err)
	}
	if err := st.SetPodMember(ctx, pod.ID, viewer.ID, model.PodRoleViewer); err != nil {
		t.Fatalf("SetPodMember viewer: %v", err)
	}

	doReq := func(user, method, path, body string, extraHdrs map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, rd)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if user != "" {
			req.Header.Set("X-Forwarded-User", user)
		}
		for k, v := range extraHdrs {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. ACL & CSRF checks on POST /api/pods/{podID}/packages/build:
	// Unauthenticated -> 401
	if rec := doReq("", http.MethodPost, "/api/pods/"+pod.ID+"/packages/build", `{"packages":["jq"]}`, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", rec.Code)
	}
	// Cross-tenant outsider -> 404
	if rec := doReq(outsider.ID, http.MethodPost, "/api/pods/"+pod.ID+"/packages/build", `{"packages":["jq"]}`, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("outsider status = %d, want 404", rec.Code)
	}
	// Viewer -> 404
	if rec := doReq(viewer.ID, http.MethodPost, "/api/pods/"+pod.ID+"/packages/build", `{"packages":["jq"]}`, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("viewer status = %d, want 404", rec.Code)
	}
	// Editor -> 404 (owner-only!)
	if rec := doReq(editor.ID, http.MethodPost, "/api/pods/"+pod.ID+"/packages/build", `{"packages":["jq"]}`, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("editor status = %d, want 404", rec.Code)
	}
	// Cross-origin CSRF rejected -> 403
	if rec := doReq(owner.ID, http.MethodPost, "/api/pods/"+pod.ID+"/packages/build", `{"packages":["jq"]}`, map[string]string{"Origin": "https://evil.example"}); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin status = %d, want 403", rec.Code)
	}

	// Verify MemberRole is surfaced on GET /api/pods for owner vs editor.
	ownerList := doReq(owner.ID, http.MethodGet, "/api/pods", "", nil)
	var ownerPods []model.PodWithDetails
	_ = json.Unmarshal(ownerList.Body.Bytes(), &ownerPods)
	if len(ownerPods) != 1 || ownerPods[0].MemberRole != model.PodRoleOwner {
		t.Fatalf("owner GET /api/pods member_role = %+v", ownerPods)
	}
	editorList := doReq(editor.ID, http.MethodGet, "/api/pods", "", nil)
	var editorPods []model.PodWithDetails
	_ = json.Unmarshal(editorList.Body.Bytes(), &editorPods)
	if len(editorPods) != 1 || editorPods[0].MemberRole != model.PodRoleEditor {
		t.Fatalf("editor GET /api/pods member_role = %+v", editorPods)
	}

	// 2. Invalid package names rejected with 400 BEFORE starting NDJSON stream.
	for _, badBody := range []string{
		`{"packages":["emacs-nox; rm -rf /"]}`,
		`{"packages":["--allow-unauthenticated"]}`,
		`{"packages":["pkg=1.0"]}`,
		`{"packages":["../foo"]}`,
	} {
		rec := doReq(owner.ID, http.MethodPost, "/api/pods/"+pod.ID+"/packages/build", badBody, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad payload %s: status = %d, want 400 (%s)", badBody, rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
			t.Fatalf("expected JSON error response on 400, got Content-Type %q", ct)
		}
	}
	sb.mu.Lock()
	if len(sb.buildCalls) != 0 {
		t.Fatalf("BuildPodImage must not be called on invalid package names, got %d calls", len(sb.buildCalls))
	}
	sb.mu.Unlock()

	// 3. Encrypted Pod lock check (423 Locked while locked, 200 once unlocked).
	encPod, err := st.CreatePod(ctx, model.Pod{
		OwnerUserID:     owner.ID,
		CreatedBy:       owner.ID,
		Slug:            "secretbox",
		DisplayName:     "Secret Box",
		Encrypted:       true,
		AutoLockSeconds: 3600,
	})
	if err != nil {
		t.Fatalf("CreatePod encrypted: %v", err)
	}
	lockedRec := doReq(owner.ID, http.MethodPost, "/api/pods/"+encPod.ID+"/packages/build", `{"packages":["jq"]}`, nil)
	if lockedRec.Code != http.StatusLocked {
		t.Fatalf("locked encrypted pod status = %d, want 423 (%s)", lockedRec.Code, lockedRec.Body.String())
	}
	// PUT /api/pods/{podID} with extra_packages while locked must ALSO return 423 Locked!
	lockedPutRec := doReq(owner.ID, http.MethodPut, "/api/pods/"+encPod.ID, `{"display_name":"Secret Box","extra_packages":["jq"]}`, nil)
	if lockedPutRec.Code != http.StatusLocked {
		t.Fatalf("locked PUT extra_packages status = %d, want 423 (%s)", lockedPutRec.Code, lockedPutRec.Body.String())
	}
	vt.UnlockPodWithDEK(encPod, bytes.Repeat([]byte{0x42}, 32))
	// Seed an encrypted env secret and verify building packages preserves it intact.
	putEnvRec := doReq(owner.ID, http.MethodPut, "/api/pods/"+encPod.ID, `{"display_name":"Secret Box","env":{"API_TOKEN":"super-secret-val"}}`, nil)
	if putEnvRec.Code != http.StatusOK {
		t.Fatalf("unlocked PUT env status = %d: %s", putEnvRec.Code, putEnvRec.Body.String())
	}
	unlockedRec := doReq(owner.ID, http.MethodPost, "/api/pods/"+encPod.ID+"/packages/build", `{"packages":["jq"]}`, nil)
	if unlockedRec.Code != http.StatusOK {
		t.Fatalf("unlocked encrypted pod status = %d, want 200 (%s)", unlockedRec.Code, unlockedRec.Body.String())
	}
	encAfterBuild, err := st.GetPod(ctx, encPod.ID)
	if err != nil {
		t.Fatalf("GetPod encAfterBuild: %v", err)
	}
	if encAfterBuild.Env["API_TOKEN"] != "super-secret-val" || !reflect.DeepEqual(encAfterBuild.ExtraPackages, []string{"jq"}) {
		t.Fatalf("encrypted Pod env or extra_packages corrupted after build: env=%+v pkgs=%+v", encAfterBuild.Env, encAfterBuild.ExtraPackages)
	}

	// 4. Happy-path NDJSON streaming + DB persistence + VM reset.
	sb.mu.Lock()
	sb.resetPods = nil
	sb.buildCalls = nil
	sb.mu.Unlock()

	rec := doReq(owner.ID, http.MethodPost, "/api/pods/"+pod.ID+"/packages/build", `{"packages":["  emacs-nox ","ffmpeg","emacs-nox"]}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("happy build status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/x-ndjson") {
		t.Fatalf("Content-Type = %q, want application/x-ndjson", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	if nosniff := rec.Header().Get("X-Content-Type-Options"); nosniff != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", nosniff)
	}

	frames := decodeNDJSONFrames(t, rec.Body.String())
	if len(frames) != 4 {
		t.Fatalf("expected 3 log frames + 1 done frame, got %d: %+v", len(frames), frames)
	}
	for i := 0; i < 3; i++ {
		if frames[i].Type != "log" || frames[i].Line != sb.buildLogs[i] {
			t.Fatalf("frame[%d] = %+v, want log %q", i, frames[i], sb.buildLogs[i])
		}
	}
	done := frames[3]
	wantPkgs := []string{"emacs-nox", "ffmpeg"}
	wantImg := sandbox.PodCustomImageName(pod)
	if done.Type != "done" || done.Image != wantImg || !done.Restarted || !reflect.DeepEqual(done.Packages, wantPkgs) {
		t.Fatalf("done frame = %+v, want image=%q restarted=true packages=%v", done, wantImg, wantPkgs)
	}

	persisted, err := st.GetPod(ctx, pod.ID)
	if err != nil {
		t.Fatalf("GetPod after build: %v", err)
	}
	if !reflect.DeepEqual(persisted.ExtraPackages, wantPkgs) {
		t.Fatalf("persisted ExtraPackages = %#v, want %#v", persisted.ExtraPackages, wantPkgs)
	}
	sb.mu.Lock()
	if len(sb.resetPods) != 1 || sb.resetPods[0] != pod.ID {
		t.Fatalf("expected ResetPodVM(%q), got %v", pod.ID, sb.resetPods)
	}
	sb.mu.Unlock()

	// 5. Failed apt build emits NDJSON error frame and does NOT corrupt saved ExtraPackages!
	sb.mu.Lock()
	sb.buildErr = errors.New(`docker build: E: Unable to locate package typo-nonexistent-pkg`)
	sb.resetPods = nil
	sb.mu.Unlock()

	failRec := doReq(owner.ID, http.MethodPost, "/api/pods/"+pod.ID+"/packages/build", `{"packages":["typo-nonexistent-pkg"]}`, nil)
	if failRec.Code != http.StatusOK {
		t.Fatalf("streamed build failure status = %d, want 200 NDJSON", failRec.Code)
	}
	failFrames := decodeNDJSONFrames(t, failRec.Body.String())
	lastFail := failFrames[len(failFrames)-1]
	if lastFail.Type != "error" || !strings.Contains(lastFail.Error, "typo-nonexistent-pkg") {
		t.Fatalf("expected final error frame, got %+v", failFrames)
	}
	afterFail, _ := st.GetPod(ctx, pod.ID)
	if !reflect.DeepEqual(afterFail.ExtraPackages, wantPkgs) {
		t.Fatalf("failed build corrupted saved ExtraPackages: got %#v, want %#v", afterFail.ExtraPackages, wantPkgs)
	}
	sb.mu.Lock()
	if len(sb.resetPods) != 0 {
		t.Fatalf("ResetPodVM must not run when build fails, got %v", sb.resetPods)
	}
	sb.buildErr = nil
	sb.mu.Unlock()

	// 6. PUT /api/pods/{podID}: omitting extra_packages preserves saved packages;
	//    invalid extra_packages returns 400; explicit extra_packages updates cleanly.
	putKeep := doReq(owner.ID, http.MethodPut, "/api/pods/"+pod.ID, `{"display_name":"Dev Box Renamed"}`, nil)
	if putKeep.Code != http.StatusOK {
		t.Fatalf("PUT keep status = %d: %s", putKeep.Code, putKeep.Body.String())
	}
	afterPutKeep, _ := st.GetPod(ctx, pod.ID)
	if afterPutKeep.DisplayName != "Dev Box Renamed" || !reflect.DeepEqual(afterPutKeep.ExtraPackages, wantPkgs) {
		t.Fatalf("PUT omitting extra_packages altered ExtraPackages: %+v", afterPutKeep)
	}

	putBad := doReq(owner.ID, http.MethodPut, "/api/pods/"+pod.ID, `{"display_name":"Dev Box","extra_packages":["bad;pkg"]}`, nil)
	if putBad.Code != http.StatusBadRequest {
		t.Fatalf("PUT invalid extra_packages status = %d, want 400", putBad.Code)
	}

	putValid := doReq(owner.ID, http.MethodPut, "/api/pods/"+pod.ID, `{"display_name":"Dev Box","extra_packages":["sqlite3","ripgrep"]}`, nil)
	if putValid.Code != http.StatusOK {
		t.Fatalf("PUT valid extra_packages status = %d: %s", putValid.Code, putValid.Body.String())
	}
	afterPutValid, _ := st.GetPod(ctx, pod.ID)
	if !reflect.DeepEqual(afterPutValid.ExtraPackages, []string{"sqlite3", "ripgrep"}) {
		t.Fatalf("after PUT valid ExtraPackages = %#v", afterPutValid.ExtraPackages)
	}

	// 7. Empty-list build reverts cleanly to base image (image="", packages=[], restarted=true).
	sb.mu.Lock()
	sb.buildLogs = []string{"Cleared extra apt packages; reverted to base image ratchet-sandbox:latest"}
	sb.resetPods = nil
	sb.mu.Unlock()

	clearRec := doReq(owner.ID, http.MethodPost, "/api/pods/"+pod.ID+"/packages/build", `{"packages":[]}`, nil)
	if clearRec.Code != http.StatusOK {
		t.Fatalf("clear build status = %d: %s", clearRec.Code, clearRec.Body.String())
	}
	clearFrames := decodeNDJSONFrames(t, clearRec.Body.String())
	clearDone := clearFrames[len(clearFrames)-1]
	if clearDone.Type != "done" || clearDone.Image != "" || len(clearDone.Packages) != 0 || !clearDone.Restarted {
		t.Fatalf("clearDone = %+v", clearDone)
	}
	// Verify `"packages":[]` (not null or omitted) in wire JSON.
	if !strings.Contains(clearRec.Body.String(), `"packages":[]`) {
		t.Fatalf("expected non-null empty packages array in done event: %s", clearRec.Body.String())
	}
	afterClear, _ := st.GetPod(ctx, pod.ID)
	if len(afterClear.ExtraPackages) != 0 {
		t.Fatalf("expected cleared ExtraPackages in DB, got %#v", afterClear.ExtraPackages)
	}
}

func TestPodArchiveExtraPackagesRoundTripAndValidation(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := config.Config{
		AuthMode:             "proxy",
		AuthUserHeader:       "X-Forwarded-User",
		DataDir:              filepath.Join(tmp, "data"),
		BlobsDir:             filepath.Join(tmp, "blobs"),
		LLMDefaultModel:      "llm-default",
		DefaultContextTokens: 4096,
	}
	sb := newFakeSandbox()
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Actor:           &fakeActor{st: st},
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})

	do := func(method, path string, body []byte, contentType string) *httptest.ResponseRecorder {
		t.Helper()
		var rd io.Reader
		if body != nil {
			rd = bytes.NewReader(body)
		}
		req := httptest.NewRequest(method, path, rd)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	ctx := context.Background()
	owner, err := st.EnsureUser(ctx, "ryan@rymcg.tech", "ryan@rymcg.tech", model.UserRoleAdmin)
	if err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}
	srcPod, err := st.CreatePod(ctx, model.Pod{
		OwnerUserID:   owner.ID,
		CreatedBy:     owner.ID,
		Slug:          "pkgsrc",
		DisplayName:   "Pkg Source",
		ExtraPackages: []string{"emacs-nox", "ffmpeg"},
	})
	if err != nil {
		t.Fatalf("CreatePod srcPod: %v", err)
	}

	// 1. Export Pod — fakeSandbox serializes workspaceFiles (including the
	//    archive manifest) into the exported archive stream and unlinks the
	//    manifest from live /workspace right after.
	expRec := do(http.MethodGet, "/api/pods/"+srcPod.ID+"/workspace/export", nil, "")
	if expRec.Code != http.StatusOK {
		t.Fatalf("export status = %d: %s", expRec.Code, expRec.Body.String())
	}
	archiveBytes := append([]byte(nil), expRec.Body.Bytes()...)

	var archiveFiles map[string][]byte
	if err := json.Unmarshal(archiveBytes, &archiveFiles); err != nil {
		t.Fatalf("decode fakeSandbox archive map: %v", err)
	}
	manifestBytes := archiveFiles["/workspace/.ratchet-pod-archive.json"]
	if len(manifestBytes) == 0 {
		t.Fatal("expected exported archive to contain /workspace/.ratchet-pod-archive.json")
	}

	// 2. Import into fresh destination Pod preserves ExtraPackages.
	dstPod, err := st.CreatePod(ctx, model.Pod{
		OwnerUserID: owner.ID,
		CreatedBy:   owner.ID,
		Slug:        "pkgdst",
		DisplayName: "Pkg Dest",
	})
	if err != nil {
		t.Fatalf("CreatePod dstPod: %v", err)
	}

	impRec := do(http.MethodPost, "/api/pods/"+dstPod.ID+"/workspace/import", archiveBytes, "application/x-7z-compressed")
	if impRec.Code != http.StatusOK {
		t.Fatalf("import status = %d: %s", impRec.Code, impRec.Body.String())
	}
	restoredDst, err := st.GetPod(ctx, dstPod.ID)
	if err != nil {
		t.Fatalf("GetPod dstPod: %v", err)
	}
	if !reflect.DeepEqual(restoredDst.ExtraPackages, []string{"emacs-nox", "ffmpeg"}) {
		t.Fatalf("restored ExtraPackages = %#v, want [emacs-nox ffmpeg]", restoredDst.ExtraPackages)
	}
	// Verify handleImportWorkspace tore down the pre-manifest base extraction
	// container via ResetPodVM so the next boot uses/auto-builds the derived image.
	sb.mu.Lock()
	gotResets := append([]string(nil), sb.resetPods...)
	sb.mu.Unlock()
	if len(gotResets) != 1 || gotResets[0] != dstPod.ID {
		t.Fatalf("expected handleImportWorkspace to ResetPodVM(%q) after restoring ExtraPackages, got %v", dstPod.ID, gotResets)
	}

	// 3. Tampered archive manifest with invalid apt package name is rejected with 400 (and rolled back).
	tamperedPod, err := st.CreatePod(ctx, model.Pod{
		OwnerUserID: owner.ID,
		CreatedBy:   owner.ID,
		Slug:        "tampered",
		DisplayName: "Tampered",
	})
	if err != nil {
		t.Fatalf("CreatePod tamperedPod: %v", err)
	}
	var rawManifest map[string]any
	if err := json.Unmarshal(manifestBytes, &rawManifest); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	podMeta, _ := rawManifest["pod"].(map[string]any)
	podMeta["extra_packages"] = []string{"emacs-nox; rm -rf /"}
	badManifestBytes, _ := json.Marshal(rawManifest)
	badArchiveFiles := map[string][]byte{
		"/workspace/.ratchet-pod-archive.json": badManifestBytes,
	}
	badArchiveBytes, _ := json.Marshal(badArchiveFiles)

	badImpRec := do(http.MethodPost, "/api/pods/"+tamperedPod.ID+"/workspace/import?rollback_on_error=1", badArchiveBytes, "application/x-7z-compressed")
	if badImpRec.Code != http.StatusBadRequest {
		t.Fatalf("tampered import status = %d, want 400: %s", badImpRec.Code, badImpRec.Body.String())
	}
	if _, err := st.GetPod(ctx, tamperedPod.ID); err == nil {
		t.Fatal("expected tampered Pod to be rolled back on 400")
	}
}
