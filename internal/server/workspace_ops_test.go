package server_test

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/ui"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

func TestWorkspaceDeleteRenameAndMoveEndpoints(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	vt := vault.New()
	hub := actor.NewEventHub()
	eventsCh, unsub := hub.Subscribe()
	defer unsub()

	sb := newFakeSandbox()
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
		Slug:         "ws-ops",
		DisplayName:  "Workspace Ops",
		SandboxImage: "ratchet-sandbox:latest",
	})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	if err := st.SetPodMember(ctx, pod.ID, owner.ID, model.PodRoleOwner); err != nil {
		t.Fatal(err)
	}
	if err := st.SetPodMember(ctx, pod.ID, editor.ID, model.PodRoleEditor); err != nil {
		t.Fatal(err)
	}
	if err := st.SetPodMember(ctx, pod.ID, viewer.ID, model.PodRoleViewer); err != nil {
		t.Fatal(err)
	}

	encPod, err := st.CreatePod(ctx, model.Pod{
		OwnerUserID:  owner.ID,
		CreatedBy:    owner.ID,
		Slug:         "ws-enc",
		DisplayName:  "Encrypted Ops",
		SandboxImage: "ratchet-sandbox:latest",
		Encrypted:    true,
		EncryptedDEK: "sealed-dek",
	})
	if err != nil {
		t.Fatalf("CreatePod encPod: %v", err)
	}
	if err := st.SetPodMember(ctx, encPod.ID, owner.ID, model.PodRoleOwner); err != nil {
		t.Fatal(err)
	}

	postJSON := func(user, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if user != "" {
			req.Header.Set("X-Forwarded-User", user)
		}
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}

	drainWorkspaceEvents := func(podID string) []model.WorkspaceChangedPayload {
		var out []model.WorkspaceChangedPayload
		for {
			select {
			case ev := <-eventsCh:
				if ev.Type == "workspace_changed" && ev.PodID == podID {
					if p, ok := ev.Payload.(model.WorkspaceChangedPayload); ok {
						out = append(out, p)
					}
				}
			default:
				return out
			}
		}
	}

	// Seed files & directories in fakeSandbox.
	sb.mu.Lock()
	sb.dirs["/workspace/src"] = true
	sb.dirs["/workspace/src/sub"] = true
	sb.dirs["/workspace/dest"] = true
	sb.dirs["/workspace/docs"] = true
	sb.bytes["/workspace/readme.md"] = []byte("hello")
	sb.bytes["/workspace/src/main.go"] = []byte("package main")
	sb.bytes["/workspace/src/sub/util.go"] = []byte("package sub")
	sb.bytes["/workspace/docs/main.go"] = []byte("colliding")
	sb.bytes["/workspace/dest/existing.txt"] = []byte("stay")
	sb.bytes["/workspace/src/existing.txt"] = []byte("collide")
	sb.bytes["/workspace/enc-file.txt"] = []byte("secret")
	sb.mu.Unlock()

	// 1. ACL & CSRF checks: viewer CAN list workspace (200), but viewer & outsider are rejected on mutating endpoints (404/403 via withPodAccess), and cross-origin CSRF returns 403.
	listReq := httptest.NewRequest(http.MethodGet, "/api/pods/"+pod.ID+"/workspace/list?path=/workspace", nil)
	listReq.Header.Set("X-Forwarded-User", viewer.ID)
	listRR := httptest.NewRecorder()
	srv.ServeHTTP(listRR, listReq)
	if listRR.Code != http.StatusOK {
		t.Fatalf("viewer workspace/list status = %d, want 200: %s", listRR.Code, listRR.Body.String())
	}

	for _, tc := range []struct {
		endpoint string
		body     string
	}{
		{"/api/pods/" + pod.ID + "/workspace/delete", `{"paths":["/workspace/readme.md"]}`},
		{"/api/pods/" + pod.ID + "/workspace/rename", `{"path":"/workspace/readme.md","new_name":"README.md"}`},
		{"/api/pods/" + pod.ID + "/workspace/move", `{"paths":["/workspace/readme.md"],"dest_dir":"/workspace/dest"}`},
	} {
		rr := postJSON(viewer.ID, tc.endpoint, tc.body)
		if rr.Code != http.StatusNotFound && rr.Code != http.StatusForbidden {
			t.Fatalf("viewer %s status = %d, want 404/403: %s", tc.endpoint, rr.Code, rr.Body.String())
		}
		rrOut := postJSON(outsider.ID, tc.endpoint, tc.body)
		if rrOut.Code != http.StatusNotFound && rrOut.Code != http.StatusForbidden {
			t.Fatalf("outsider %s status = %d, want 404/403: %s", tc.endpoint, rrOut.Code, rrOut.Body.String())
		}
		csrfReq := httptest.NewRequest(http.MethodPost, tc.endpoint, strings.NewReader(tc.body))
		csrfReq.Header.Set("Content-Type", "application/json")
		csrfReq.Header.Set("X-Forwarded-User", owner.ID)
		csrfReq.Header.Set("Origin", "https://evil.example")
		csrfRR := httptest.NewRecorder()
		srv.ServeHTTP(csrfRR, csrfReq)
		if csrfRR.Code != http.StatusForbidden {
			t.Fatalf("cross-origin %s status = %d, want 403", tc.endpoint, csrfRR.Code)
		}
	}

	// 2. Locked encrypted Pod returns 423 Locked on all 3 endpoints; unlocking permits mutation.
	for _, tc := range []struct {
		endpoint string
		body     string
	}{
		{"/api/pods/" + encPod.ID + "/workspace/delete", `{"paths":["/workspace/enc-file.txt"]}`},
		{"/api/pods/" + encPod.ID + "/workspace/rename", `{"path":"/workspace/enc-file.txt","new_name":"renamed.txt"}`},
		{"/api/pods/" + encPod.ID + "/workspace/move", `{"paths":["/workspace/enc-file.txt"],"dest_dir":"/workspace/dest"}`},
	} {
		rr := postJSON(owner.ID, tc.endpoint, tc.body)
		if rr.Code != http.StatusLocked {
			t.Fatalf("locked %s status = %d, want 423: %s", tc.endpoint, rr.Code, rr.Body.String())
		}
	}
	vt.UnlockPodWithDEK(encPod, bytes.Repeat([]byte{0x42}, 32))
	rrEnc := postJSON(owner.ID, "/api/pods/"+encPod.ID+"/workspace/rename", `{"path":"/workspace/enc-file.txt","new_name":"unlocked.txt"}`)
	if rrEnc.Code != http.StatusOK {
		t.Fatalf("unlocked encrypted rename status = %d, want 200: %s", rrEnc.Code, rrEnc.Body.String())
	}
	_ = drainWorkspaceEvents(encPod.ID)
	vt.LockPod(encPod.ID)

	// 3. 400 Bad Request validation: root, .ratchet, traversal, bad new_name, unknown JSON fields, dir-into-self.
	badRequests := []struct {
		name     string
		endpoint string
		body     string
	}{
		{"empty delete paths", "/workspace/delete", `{"paths":[]}`},
		{"delete root", "/workspace/delete", `{"paths":["/workspace"]}`},
		{"delete .ratchet", "/workspace/delete", `{"paths":["/workspace/.ratchet/procs"]}`},
		{"delete traversal", "/workspace/delete", `{"paths":["/workspace/../etc/passwd"]}`},
		{"unknown field", "/workspace/delete", `{"paths":["/workspace/readme.md"],"extra":1}`},
		{"trailing json", "/workspace/delete", `{"paths":["/workspace/readme.md"]}{}`},
		{"rename slash in name", "/workspace/rename", `{"path":"/workspace/readme.md","new_name":"sub/readme.md"}`},
		{"rename dotdot", "/workspace/rename", `{"path":"/workspace/readme.md","new_name":".."}`},
		{"rename to .ratchet", "/workspace/rename", `{"path":"/workspace/readme.md","new_name":".ratchet"}`},
		{"move dir into self", "/workspace/move", `{"paths":["/workspace/src"],"dest_dir":"/workspace/src"}`},
		{"move dir into descendant", "/workspace/move", `{"paths":["/workspace/src"],"dest_dir":"/workspace/src/sub"}`},
		{"move into .ratchet", "/workspace/move", `{"paths":["/workspace/readme.md"],"dest_dir":"/workspace/.ratchet"}`},
		{"move into regular file", "/workspace/move", `{"paths":["/workspace/src/main.go"],"dest_dir":"/workspace/readme.md"}`},
	}
	for _, tc := range badRequests {
		rr := postJSON(editor.ID, "/api/pods/"+pod.ID+tc.endpoint, tc.body)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400: %s", tc.name, rr.Code, rr.Body.String())
		}
	}

	// 4. 404 Not Found on missing targets.
	if rr := postJSON(editor.ID, "/api/pods/"+pod.ID+"/workspace/delete", `{"paths":["/workspace/nope.txt"]}`); rr.Code != http.StatusNotFound {
		t.Fatalf("delete missing status = %d, want 404: %s", rr.Code, rr.Body.String())
	}
	if rr := postJSON(editor.ID, "/api/pods/"+pod.ID+"/workspace/rename", `{"path":"/workspace/nope.txt","new_name":"ok.txt"}`); rr.Code != http.StatusNotFound {
		t.Fatalf("rename missing status = %d, want 404: %s", rr.Code, rr.Body.String())
	}
	if rr := postJSON(editor.ID, "/api/pods/"+pod.ID+"/workspace/move", `{"paths":["/workspace/readme.md"],"dest_dir":"/workspace/no-such-dir"}`); rr.Code != http.StatusNotFound {
		t.Fatalf("move missing dest_dir status = %d, want 404: %s", rr.Code, rr.Body.String())
	}

	// 5. Rename happy path + 409 Conflict + workspace_changed SSE broadcast (PodRoleEditor).
	_ = drainWorkspaceEvents(pod.ID)
	if rr := postJSON(editor.ID, "/api/pods/"+pod.ID+"/workspace/rename", `{"path":"/workspace/src/existing.txt","new_name":"main.go"}`); rr.Code != http.StatusConflict {
		t.Fatalf("rename collision status = %d, want 409: %s", rr.Code, rr.Body.String())
	}
	rrRen := postJSON(editor.ID, "/api/pods/"+pod.ID+"/workspace/rename", `{"path":"/workspace/readme.md","new_name":"GUIDE.md"}`)
	if rrRen.Code != http.StatusOK {
		t.Fatalf("rename happy path status = %d, want 200: %s", rrRen.Code, rrRen.Body.String())
	}
	var renResp model.WorkspaceRenameResponse
	if err := json.Unmarshal(rrRen.Body.Bytes(), &renResp); err != nil {
		t.Fatalf("decode rename resp: %v", err)
	}
	if renResp.From != "/workspace/readme.md" || renResp.To != "/workspace/GUIDE.md" || renResp.Name != "GUIDE.md" {
		t.Fatalf("unexpected rename response: %+v", renResp)
	}
	evs := drainWorkspaceEvents(pod.ID)
	if len(evs) != 1 || evs[0].Reason != "rename" || !reflect.DeepEqual(evs[0].Paths, []string{"/workspace/readme.md", "/workspace/GUIDE.md"}) {
		t.Fatalf("rename SSE events = %+v", evs)
	}

	// 6. Move 409 collisions (existing target & duplicate basenames in batch) are atomic, then happy path move + SSE.
	if rr := postJSON(editor.ID, "/api/pods/"+pod.ID+"/workspace/move", `{"paths":["/workspace/GUIDE.md","/workspace/src/existing.txt"],"dest_dir":"/workspace/dest"}`); rr.Code != http.StatusConflict {
		t.Fatalf("move existing collision status = %d, want 409: %s", rr.Code, rr.Body.String())
	}
	if rr := postJSON(editor.ID, "/api/pods/"+pod.ID+"/workspace/move", `{"paths":["/workspace/src/main.go","/workspace/docs/main.go"],"dest_dir":"/workspace/dest"}`); rr.Code != http.StatusConflict {
		t.Fatalf("move duplicate basename status = %d, want 409: %s", rr.Code, rr.Body.String())
	}
	// GUIDE.md must still be at /workspace/GUIDE.md after atomic precheck rejection!
	sb.mu.Lock()
	_, guideStillRoot := sb.bytes["/workspace/GUIDE.md"]
	sb.mu.Unlock()
	if !guideStillRoot {
		t.Fatal("GUIDE.md was partially moved despite 409 collision")
	}

	_ = drainWorkspaceEvents(pod.ID)
	rrMv := postJSON(editor.ID, "/api/pods/"+pod.ID+"/workspace/move", `{"paths":["/workspace/GUIDE.md","/workspace/src/sub"],"dest_dir":"/workspace/dest"}`)
	if rrMv.Code != http.StatusOK {
		t.Fatalf("move happy path status = %d, want 200: %s", rrMv.Code, rrMv.Body.String())
	}
	var mvResp model.WorkspaceMoveResponse
	if err := json.Unmarshal(rrMv.Body.Bytes(), &mvResp); err != nil {
		t.Fatalf("decode move resp: %v", err)
	}
	wantMoved := []model.WorkspaceMovedItem{
		{From: "/workspace/GUIDE.md", To: "/workspace/dest/GUIDE.md"},
		{From: "/workspace/src/sub", To: "/workspace/dest/sub"},
	}
	if mvResp.DestDir != "/workspace/dest" || !reflect.DeepEqual(mvResp.Moved, wantMoved) {
		t.Fatalf("unexpected move response: %+v", mvResp)
	}
	evs = drainWorkspaceEvents(pod.ID)
	if len(evs) != 1 || evs[0].Reason != "move" || !reflect.DeepEqual(evs[0].Paths, []string{
		"/workspace/GUIDE.md", "/workspace/dest/GUIDE.md",
		"/workspace/src/sub", "/workspace/dest/sub",
	}) {
		t.Fatalf("move SSE events = %+v", evs)
	}

	// 7. Delete happy path (directory + descendant deduped) + workspace_changed SSE broadcast.
	_ = drainWorkspaceEvents(pod.ID)
	rrDel := postJSON(editor.ID, "/api/pods/"+pod.ID+"/workspace/delete", `{"paths":["/workspace/dest/sub/util.go","/workspace/dest/sub","/workspace/dest/GUIDE.md"]}`)
	if rrDel.Code != http.StatusOK {
		t.Fatalf("delete happy path status = %d, want 200: %s", rrDel.Code, rrDel.Body.String())
	}
	var delResp model.WorkspaceDeleteResponse
	if err := json.Unmarshal(rrDel.Body.Bytes(), &delResp); err != nil {
		t.Fatalf("decode delete resp: %v", err)
	}
	if !reflect.DeepEqual(delResp.Deleted, []string{"/workspace/dest/sub", "/workspace/dest/GUIDE.md"}) {
		t.Fatalf("deleted = %+v", delResp.Deleted)
	}
	evs = drainWorkspaceEvents(pod.ID)
	if len(evs) != 1 || evs[0].Reason != "delete" || !reflect.DeepEqual(evs[0].Paths, []string{"/workspace/dest/sub", "/workspace/dest/GUIDE.md"}) {
		t.Fatalf("delete SSE events = %+v", evs)
	}

	// 8. HTTP payload size (> 1 MiB -> 413) and batch count (> 500 paths -> 400) limits.
	oversizedPadding := strings.Repeat("a", (1<<20)+1024)
	for _, tc := range []struct {
		name     string
		endpoint string
		body     string
	}{
		{"delete >1MiB", "/workspace/delete", `{"paths":["/workspace/` + oversizedPadding + `"]}`},
		{"rename >1MiB", "/workspace/rename", `{"path":"/workspace/src/main.go","new_name":"` + oversizedPadding + `"}`},
		{"move >1MiB", "/workspace/move", `{"paths":["/workspace/src/main.go"],"dest_dir":"/workspace/` + oversizedPadding + `"}`},
	} {
		rr := postJSON(editor.ID, "/api/pods/"+pod.ID+tc.endpoint, tc.body)
		if rr.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("%s: status = %d, want 413: %s", tc.name, rr.Code, rr.Body.String())
		}
	}

	tooManyPaths := make([]string, model.MaxWorkspaceBatchPaths+1)
	for i := range tooManyPaths {
		tooManyPaths[i] = "/workspace/src/main.go"
	}
	tooManyDelBody, err := json.Marshal(model.WorkspaceDeleteRequest{Paths: tooManyPaths})
	if err != nil {
		t.Fatalf("marshal >500 delete paths: %v", err)
	}
	if rr := postJSON(editor.ID, "/api/pods/"+pod.ID+"/workspace/delete", string(tooManyDelBody)); rr.Code != http.StatusBadRequest {
		t.Fatalf("delete >500 paths status = %d, want 400: %s", rr.Code, rr.Body.String())
	}
	tooManyMoveBody, err := json.Marshal(model.WorkspaceMoveRequest{Paths: tooManyPaths, DestDir: "/workspace/dest"})
	if err != nil {
		t.Fatalf("marshal >500 move paths: %v", err)
	}
	if rr := postJSON(editor.ID, "/api/pods/"+pod.ID+"/workspace/move", string(tooManyMoveBody)); rr.Code != http.StatusBadRequest {
		t.Fatalf("move >500 paths status = %d, want 400: %s", rr.Code, rr.Body.String())
	}
}
