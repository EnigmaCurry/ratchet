package server_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/bashgate"
	"github.com/EnigmaCurry/ratchet/internal/compaction"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/ui"
	"github.com/EnigmaCurry/ratchet/internal/vault"
	_ "modernc.org/sqlite"
)

// lateApproval calls approve once, right after the approved commands were cancelled.
type lateApproval struct {
	*actor.Engine
	approve func()
}

func (a *lateApproval) CancelApprovedBashApprovalsForPod(ctx context.Context, podID, by string) int {
	n := a.Engine.CancelApprovedBashApprovalsForPod(ctx, podID, by)
	if f := a.approve; f != nil {
		a.approve = nil
		f()
	}
	return n
}

func TestSecurityServerApprovalsACLsIDORCSRFAndEncryptionAtRest(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "ratchet.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	vt := vault.New()
	st.SetKeyring(vt)
	hub := actor.NewEventHub()
	sb := newFakeSandbox()
	llm := &stubLLMClient{}
	comp := compaction.NewCompactor(st, llm, 80, 60, 65536)

	cfg := config.Config{
		AuthMode:             "proxy",
		AuthUserHeader:       "X-Forwarded-User",
		PublicURL:            "https://ratchet.example",
		DataDir:              filepath.Join(tmp, "data"),
		BlobsDir:             filepath.Join(tmp, "blobs"),
		SandboxImage:         "ratchet-sandbox:latest",
		DefaultContextTokens: 4096,
		MaxBotHops:           12,
	}

	eng := actor.NewEngine(actor.Deps{
		Cfg:       cfg,
		Store:     st,
		Sandbox:   sb,
		LLM:       llm,
		Compactor: comp,
		Hub:       hub,
		IsPodLocked: func(p model.Pod) bool {
			if !p.Encrypted {
				return false
			}
			dek, ok := vt.PeekPodDEK(p.ID)
			vault.ZeroBytes(dek)
			return !ok
		},
		PeekPodDEK: vt.PeekPodDEK,
	})
	engCtx, engCancel := context.WithCancel(context.Background())
	if err := eng.Start(engCtx); err != nil {
		t.Fatalf("eng.Start: %v", err)
	}
	defer engCancel()

	late := &lateApproval{Engine: eng}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Vault:           vt,
		Hub:             hub,
		Actor:           late,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})

	ctx := context.Background()
	owner, _ := st.EnsureUser(ctx, "u-owner", "owner", model.UserRoleUser)
	otherAdmin, _ := st.EnsureUser(ctx, "u-admin", "otheradmin", model.UserRoleAdmin)
	editor, _ := st.EnsureUser(ctx, "u-editor", "editor", model.UserRoleUser)
	viewer, _ := st.EnsureUser(ctx, "u-viewer", "viewer", model.UserRoleUser)

	ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: owner.ID, Name: "stub", BaseURL: "https://llm.example/v1", Enabled: true})
	lm, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: ep.ID, OwnerUserID: owner.ID, ModelID: "m1", Enabled: true})
	_ = st.SetUserDefaultLLMModel(ctx, owner.ID, lm.ID)

	rawDEK := make([]byte, 32)
	_, _ = rand.Read(rawDEK)
	pol := bashgate.StarterPresetPolicy()
	encPod := model.Pod{
		ID:              "pod-enc-sec",
		OwnerUserID:     owner.ID,
		CreatedBy:       owner.ID,
		Slug:            "encsec",
		DisplayName:     "Encrypted Sec Pod",
		SandboxImage:    "ratchet-sandbox:latest",
		Encrypted:       true,
		AutoLockSeconds: 3600,
	}
	vt.UnlockPodWithDEK(encPod, rawDEK)
	encPod.BashApprovalPolicy = &pol
	encPod, err = st.CreatePod(ctx, encPod)
	if err != nil {
		t.Fatalf("CreatePod encrypted: %v", err)
	}
	_ = st.SetPodMember(ctx, encPod.ID, editor.ID, model.PodRoleEditor)
	_ = st.SetPodMember(ctx, encPod.ID, viewer.ID, model.PodRoleViewer)

	botA, err := st.CreateBot(ctx, model.Bot{ID: "bot-a", PodID: encPod.ID, Name: "bota", DisplayName: "Bot A"})
	if err != nil {
		t.Fatalf("CreateBot A: %v", err)
	}
	botB, err := st.CreateBot(ctx, model.Bot{ID: "bot-b", PodID: encPod.ID, Name: "botb", DisplayName: "Bot B"})
	if err != nil {
		t.Fatalf("CreateBot B: %v", err)
	}

	secretCmd := "rm -rf /workspace/TOP_SECRET_ALPHA_999"
	payload := model.BashApprovalPayload{
		Tool:    model.BashApprovalToolBash,
		Command: secretCmd,
		Cwd:     "/workspace/PRIVATE_CWD_888",
		Mode:    model.BashApprovalModeRules,
	}
	apr, err := st.CreateBashApproval(ctx, model.BashApproval{
		PodID:         encPod.ID,
		BotID:         botA.ID,
		ToolCallID:    "tc-1",
		Status:        model.BashApprovalStatusPending,
		CommandSHA256: model.ComputeBashApprovalHash(encPod.ID, botA.ID, payload),
		Payload:       payload,
		CreatedAt:     time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("CreateBashApproval: %v", err)
	}

	// Create an approved-not-yet-run row on botB so we verify POST /lock cancels it
	// while keeping botA's pending row sealed and intact (D3).
	payloadB := model.BashApprovalPayload{
		Tool:    model.BashApprovalToolBash,
		Command: "echo approved-not-yet-run",
		Cwd:     "/workspace",
		Mode:    model.BashApprovalModeAll,
	}
	aprB, err := st.CreateBashApproval(ctx, model.BashApproval{
		PodID:         encPod.ID,
		BotID:         botB.ID,
		ToolCallID:    "tc-2",
		Status:        model.BashApprovalStatusPending,
		CommandSHA256: model.ComputeBashApprovalHash(encPod.ID, botB.ID, payloadB),
		Payload:       payloadB,
		CreatedAt:     time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("CreateBashApproval B: %v", err)
	}
	if _, err := st.ApproveBashApproval(ctx, aprB.ID, botB.ID, owner.ID, aprB.CommandSHA256, "", time.Now().UTC(), nil); err != nil {
		t.Fatalf("ApproveBashApproval B: %v", err)
	}

	// 1. Inspect raw SQLite on disk: ZERO plaintext policy or approval payload!
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("raw sql.Open: %v", err)
	}
	defer rawDB.Close()
	var rawPol, rawPayload string
	if err := rawDB.QueryRow(`SELECT bash_approval_policy FROM pods WHERE id = ?`, encPod.ID).Scan(&rawPol); err != nil {
		t.Fatalf("scan raw policy: %v", err)
	}
	if err := rawDB.QueryRow(`SELECT payload_json FROM bash_approvals WHERE id = ?`, apr.ID).Scan(&rawPayload); err != nil {
		t.Fatalf("scan raw payload: %v", err)
	}
	if !strings.HasPrefix(rawPol, "enc:v1:") || strings.Contains(rawPol, "rm -rf") {
		t.Fatalf("pods.bash_approval_policy not properly sealed: %q", rawPol)
	}
	if !strings.HasPrefix(rawPayload, "enc:v1:") || strings.Contains(rawPayload, "TOP_SECRET_ALPHA_999") || strings.Contains(rawPayload, "PRIVATE_CWD_888") {
		t.Fatalf("bash_approvals.payload_json leaked plaintext at rest: %q", rawPayload)
	}

	doReq := func(user, method, path, body, origin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-Forwarded-User", user)
		req.Header.Set("Content-Type", "application/json")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}

	// 2. Non-owner ADMIN cannot approve, edit policy, or test policy on owner's Pod (404/403).
	for _, tc := range []struct {
		method, path, body string
	}{
		{"POST", "/api/bots/" + botA.ID + "/approvals/" + apr.ID, `{"decision":"approve"}`},
		{"PUT", "/api/pods/" + encPod.ID + "/bash-approval-policy", `{"mode":"off"}`},
		{"POST", "/api/pods/" + encPod.ID + "/bash-approval-policy/test", `{"command":"rm -rf /workspace"}`},
	} {
		rr := doReq(otherAdmin.ID, tc.method, tc.path, tc.body, "https://ratchet.example")
		if rr.Code != http.StatusNotFound && rr.Code != http.StatusForbidden {
			t.Fatalf("non-owner admin %s %s got %d, want 404/403: %s", tc.method, tc.path, rr.Code, rr.Body.String())
		}
	}

	// 3. Shared-Pod EDITOR & VIEWER cannot approve or edit policy (404/403).
	for _, u := range []string{editor.ID, viewer.ID} {
		rr := doReq(u, "POST", "/api/bots/"+botA.ID+"/approvals/"+apr.ID, `{"decision":"approve"}`, "https://ratchet.example")
		if rr.Code != http.StatusNotFound && rr.Code != http.StatusForbidden {
			t.Fatalf("non-owner member %s approve got %d, want 404/403", u, rr.Code)
		}
		rr = doReq(u, "PUT", "/api/pods/"+encPod.ID+"/bash-approval-policy", `{"mode":"off"}`, "https://ratchet.example")
		if rr.Code != http.StatusNotFound && rr.Code != http.StatusForbidden {
			t.Fatalf("non-owner member %s edit policy got %d, want 404/403", u, rr.Code)
		}
	}

	// 4. Cross-bot IDOR: owner posts botA's approvalID under botB's URL -> 404!
	rr := doReq(owner.ID, "POST", "/api/bots/"+botB.ID+"/approvals/"+apr.ID, `{"decision":"approve","command_sha256":"`+apr.CommandSHA256+`"}`, "https://ratchet.example")
	if rr.Code != http.StatusNotFound {
		t.Fatalf("cross-bot IDOR expected 404, got %d: %s", rr.Code, rr.Body.String())
	}

	// 5. Cross-origin CSRF blocked with 403!
	rr = doReq(owner.ID, "POST", "/api/bots/"+botA.ID+"/approvals/"+apr.ID, `{"decision":"approve"}`, "https://evil.attacker")
	if rr.Code != http.StatusForbidden {
		t.Fatalf("cross-origin CSRF approve expected 403, got %d: %s", rr.Code, rr.Body.String())
	}
	rr = doReq(owner.ID, "PUT", "/api/pods/"+encPod.ID+"/bash-approval-policy", `{"mode":"off"}`, "https://evil.attacker")
	if rr.Code != http.StatusForbidden {
		t.Fatalf("cross-origin CSRF policy edit expected 403, got %d: %s", rr.Code, rr.Body.String())
	}

	// One more is approved while the Pod is being locked.
	if _, err := st.CreateBot(ctx, model.Bot{ID: "bot-c", PodID: encPod.ID, Name: "botc"}); err != nil {
		t.Fatal(err)
	}
	payloadB.Command = "echo approved-late"
	aprC, err := st.CreateBashApproval(ctx, model.BashApproval{PodID: encPod.ID, BotID: "bot-c", Status: model.BashApprovalStatusPending,
		CommandSHA256: model.ComputeBashApprovalHash(encPod.ID, "bot-c", payloadB), Payload: payloadB})
	if err != nil {
		t.Fatal(err)
	}
	late.approve = func() {
		if _, err := st.ApproveBashApproval(ctx, aprC.ID, "bot-c", owner.ID, "", "", time.Now().UTC(), nil); err != nil {
			t.Error(err)
		}
	}

	// 6. Lock encrypted Pod via HTTP endpoint -> verify approved-not-yet-run cancelled (D3),
	// pending stays pending (sealed), 423 on all sensitive paths, and zero leaks in GET /api/pods!
	rr = doReq(owner.ID, "POST", "/api/pods/"+encPod.ID+"/lock", `{}`, "https://ratchet.example")
	if rr.Code != http.StatusOK {
		t.Fatalf("POST /lock got %d: %s", rr.Code, rr.Body.String())
	}
	var statusA, statusB string
	_ = rawDB.QueryRow(`SELECT status FROM bash_approvals WHERE id = ?`, apr.ID).Scan(&statusA)
	_ = rawDB.QueryRow(`SELECT status FROM bash_approvals WHERE id = ?`, aprB.ID).Scan(&statusB)
	if statusA != model.BashApprovalStatusPending {
		t.Fatalf("pending approval must stay pending across lock, got %q", statusA)
	}
	if got, err := st.GetBashApproval(ctx, aprC.ID); err == nil {
		t.Errorf("approval of a locked Pod can be read: %v", got.Status)
	}
	var statusC string
	_ = rawDB.QueryRow(`SELECT status FROM bash_approvals WHERE id = ?`, aprC.ID).Scan(&statusC)
	if statusC != model.BashApprovalStatusCancelled {
		t.Errorf("approval given as the Pod was locked is %q, want it cancelled", statusC)
	}
	if statusB != model.BashApprovalStatusCancelled {
		t.Fatalf("approved-not-yet-run approval must be cancelled on lock, got %q", statusB)
	}

	for _, tc := range []struct {
		method, path, body string
	}{
		{"POST", "/api/bots/" + botA.ID + "/approvals/" + apr.ID, `{"decision":"approve"}`},
		{"POST", "/api/bots/" + botA.ID + "/approvals/" + apr.ID, `{"decision":"deny"}`},
		{"PUT", "/api/pods/" + encPod.ID + "/bash-approval-policy", `{"mode":"off"}`},
		{"POST", "/api/pods/" + encPod.ID + "/bash-approval-policy/test", `{"command":"echo hi"}`},
		{"GET", "/api/bots/" + botA.ID + "/messages", ""},
	} {
		rr := doReq(owner.ID, tc.method, tc.path, tc.body, "https://ratchet.example")
		if rr.Code != http.StatusLocked {
			t.Fatalf("locked Pod %s %s expected 423, got %d: %s", tc.method, tc.path, rr.Code, rr.Body.String())
		}
		if strings.Contains(rr.Body.String(), "TOP_SECRET_ALPHA_999") || strings.Contains(rr.Body.String(), "PRIVATE_CWD_888") {
			t.Fatalf("locked Pod %s %s leaked secret text!", tc.method, tc.path)
		}
	}

	for _, p := range []string{"/api/pods", "/api/pods/" + encPod.ID} {
		rr := doReq(owner.ID, "GET", p, "", "https://ratchet.example")
		if rr.Code != http.StatusOK {
			t.Fatalf("locked GET %s got %d: %s", p, rr.Code, rr.Body.String())
		}
		bodyStr := rr.Body.String()
		if strings.Contains(bodyStr, "TOP_SECRET_ALPHA_999") || strings.Contains(bodyStr, "PRIVATE_CWD_888") || strings.Contains(bodyStr, "rm -rf") {
			t.Fatalf("locked GET %s leaked command or policy rules: %s", p, bodyStr)
		}
		if !strings.Contains(bodyStr, `"pending_approval_count":1`) {
			t.Fatalf("locked GET %s missing pending_approval_count:1: %s", p, bodyStr)
		}
	}

	// 7. PUT /api/pods/{id} (display_name edit without bash_approval_policy) while locked must NOT wipe sealed policy!
	rr = doReq(owner.ID, "PUT", "/api/pods/"+encPod.ID, `{"slug":"encsec","display_name":"Renamed While Locked","sandbox_image":"ratchet-sandbox:latest"}`, "https://ratchet.example")
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT /api/pods while locked got %d: %s", rr.Code, rr.Body.String())
	}
	vt.UnlockPodWithDEK(encPod, rawDEK)
	reloaded, err := st.GetPod(ctx, encPod.ID)
	if err != nil {
		t.Fatalf("GetPod after unlock: %v", err)
	}
	if reloaded.BashApprovalPolicy == nil || reloaded.BashApprovalPolicy.EffectiveMode() != model.BashApprovalModeRules || len(reloaded.BashApprovalPolicy.Rules) != len(pol.Rules) {
		t.Fatalf("sealed policy was corrupted by locked PUT /api/pods: %+v", reloaded.BashApprovalPolicy)
	}

	// 8. ResetPodHistory wipes bash_approvals cleanly.
	if err := st.ResetPodHistory(ctx, encPod.ID); err != nil {
		t.Fatalf("ResetPodHistory: %v", err)
	}
	if cnt, _ := st.CountPendingBashApprovalsByPod(ctx, encPod.ID, time.Now().UTC()); cnt != 0 {
		t.Fatalf("expected 0 pending approvals after ResetPodHistory, got %d", cnt)
	}
}
