package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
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
)

type stubLLMClient struct{}

func (s *stubLLMClient) CompleteStream(_ context.Context, _ model.ChatRequest, _ func(model.StreamDelta)) (model.ChatResponse, error) {
	return model.ChatResponse{Content: "ok"}, nil
}

func TestBashApprovalAPIAuthzPolicyTestAndLockedRedaction(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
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

	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Vault:           vt,
		Hub:             hub,
		Actor:           eng,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})

	ctx := context.Background()
	owner, _ := st.EnsureUser(ctx, "u-owner", "owner", model.UserRoleUser)
	editor, _ := st.EnsureUser(ctx, "u-editor", "editor", model.UserRoleUser)
	viewer, _ := st.EnsureUser(ctx, "u-viewer", "viewer", model.UserRoleUser)
	outsider, _ := st.EnsureUser(ctx, "u-outsider", "outsider", model.UserRoleUser)

	// Give owner a configured LLM endpoint/model so Approve passes requireBotLLMReady.
	ep, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID: owner.ID, Name: "stub", BaseURL: "https://llm.example/v1", Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateLLMEndpoint: %v", err)
	}
	lm, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: ep.ID, OwnerUserID: owner.ID, ModelID: "stub-1", Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateLLMModel: %v", err)
	}
	_ = st.SetUserDefaultLLMModel(ctx, owner.ID, lm.ID)

	pod, err := st.CreatePod(ctx, model.Pod{
		OwnerUserID:  owner.ID,
		CreatedBy:    owner.ID,
		Slug:         "gatepod",
		DisplayName:  "Gate Pod",
		SandboxImage: "ratchet-sandbox:latest",
	})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	_ = st.SetPodMember(ctx, pod.ID, editor.ID, model.PodRoleEditor)
	_ = st.SetPodMember(ctx, pod.ID, viewer.ID, model.PodRoleViewer)

	bot, err := st.CreateBot(ctx, model.Bot{
		ID: "bot-1", PodID: pod.ID, Name: "ops", LLMModelID: lm.ID,
	})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}

	doReq := func(user, method, path, body string) *httptest.ResponseRecorder {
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
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. Starter preset endpoint.
	if rec := doReq(owner.ID, http.MethodGet, "/api/bash-approval/preset", ""); rec.Code != http.StatusOK {
		t.Fatalf("GET preset = %d, want 200", rec.Code)
	}

	// 2. Policy PUT authz: unauth=401, outsider=404, viewer=403, editor=403, owner=200.
	validPolicy := `{"mode":"rules","timeout_hours":12,"rules":[{"action":"ask","pattern":"rm -rf *","comment":"destructive"}]}`
	if rec := doReq("", http.MethodPut, "/api/pods/"+pod.ID+"/bash-approval-policy", validPolicy); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth policy PUT = %d, want 401", rec.Code)
	}
	if rec := doReq(outsider.ID, http.MethodPut, "/api/pods/"+pod.ID+"/bash-approval-policy", validPolicy); rec.Code != http.StatusNotFound {
		t.Fatalf("outsider policy PUT = %d, want 404", rec.Code)
	}
	if rec := doReq(viewer.ID, http.MethodPut, "/api/pods/"+pod.ID+"/bash-approval-policy", validPolicy); rec.Code != http.StatusNotFound {
		t.Fatalf("viewer policy PUT = %d, want 404 (owner-only)", rec.Code)
	}
	if rec := doReq(editor.ID, http.MethodPut, "/api/pods/"+pod.ID+"/bash-approval-policy", validPolicy); rec.Code != http.StatusNotFound {
		t.Fatalf("editor policy PUT = %d, want 404 (owner-only)", rec.Code)
	}
	if rec := doReq(owner.ID, http.MethodPut, "/api/pods/"+pod.ID+"/bash-approval-policy", validPolicy); rec.Code != http.StatusOK {
		t.Fatalf("owner policy PUT = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	if rec := doReq(owner.ID, http.MethodPut, "/api/pods/"+pod.ID+"/bash-approval-policy", `{"mode":"invalid"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid policy PUT = %d, want 400", rec.Code)
	}

	// 3. Test-a-command endpoint.
	recTest := doReq(owner.ID, http.MethodPost, "/api/pods/"+pod.ID+"/bash-approval-policy/test",
		`{"command":"echo ok && rm -rf /workspace/a","human_started":true}`)
	if recTest.Code != http.StatusOK {
		t.Fatalf("test policy = %d (%s), want 200", recTest.Code, recTest.Body.String())
	}
	var testDec bashgate.Decision
	_ = json.Unmarshal(recTest.Body.Bytes(), &testDec)
	if testDec.Action != bashgate.ActionAsk || testDec.MatchedRuleIndex != 0 {
		t.Fatalf("unexpected test decision: %+v", testDec)
	}
	if n := len(testDec.ReasonParts); n < 2 || !testDec.ReasonParts[1].Command || len(testDec.Evaluations) != 2 || len(testDec.Evaluations[1].ReasonParts) != n {
		t.Errorf("no pieces of the reason: %s", recTest.Body.String())
	}

	// The test uses the Pod's own PATH.
	envPod, err := st.CreatePod(ctx, model.Pod{ID: "pod-env", OwnerUserID: owner.ID, Slug: "pod-env", Env: map[string]string{"PATH": "/workspace/bin"}})
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bashgate.Action{envPod.ID: bashgate.ActionAsk, pod.ID: bashgate.ActionAllow} {
		rec := doReq(owner.ID, http.MethodPost, "/api/pods/"+id+"/bash-approval-policy/test",
			`{"command":"echo x > /workspace/bin/git && git status","human_started":true,"policy":{"mode":"rules","timeout_hours":12,"rules":[]}}`)
		var d bashgate.Decision
		_ = json.Unmarshal(rec.Body.Bytes(), &d)
		if d.Action != want {
			t.Errorf("Pod %s: %d %s, want %s", id, rec.Code, rec.Body.String(), want)
		}
	}

	// A file tool instead of a command.
	for body, want := range map[string]string{
		`{"tool":"write_file","path":"/workspace/home/.ssh/config"%s}`:                       "ask",
		`{"tool":"edit_file","path":"/workspace/main.go","human_started":false%s}`:           "allow",
		`{"tool":"write_file","path":"~/.ssh/config"%s}`:                                     "",
		`{"tool":"edit_file","path":"/etc/gitconfig"%s}`:                                     "",
		`{"tool":"write_file"%s}`:                                                            "",
		`{"tool":"write_file","path":" ","command":"ls"%s}`:                                  "",
		`{"tool":"monitor","command":"ls"%s}`:                                                "",
		`{"tool":"bash","command":"ls"%s}`:                                                   "allow",
		`{"tool":"write_file","path":"/workspace/.git/config","command":"echo hello"%s}`:     "ask",
		`{"tool":"edit_file","path":"/workspace/a/../r/.git/config","human_started":true%s}`: "ruled",
	} {
		rules := ""
		if want == "ruled" {
			rules, want = `{"action":"allow","pattern":"edit_file /workspace/r/.git/config"}`, "allow"
		}
		rec := doReq(owner.ID, http.MethodPost, "/api/pods/"+pod.ID+"/bash-approval-policy/test", fmt.Sprintf(body, `,"policy":{"mode":"rules","rules":[`+rules+`]}`))
		var d bashgate.Decision
		_ = json.Unmarshal(rec.Body.Bytes(), &d)
		if string(d.Action) != want || (rec.Code == http.StatusOK) != (want != "") {
			t.Errorf("%s: %d %s, want %q", body, rec.Code, rec.Body.String(), want)
		}
	}

	// The same paths and answers as the tool: TestFilePathsAsTested in internal/actor.
	var paths map[string]string
	if raw, err := os.ReadFile("../bashgate/testdata/file-paths.json"); err != nil || json.Unmarshal(raw, &paths) != nil || len(paths) < 20 {
		t.Fatal("no paths", err)
	}
	for _, mode := range []string{"rules", "all"} {
		for path, want := range paths {
			body, _ := json.Marshal(map[string]any{"tool": "write_file", "path": path, "policy": map[string]any{"mode": mode, "rules": []any{}}})
			rec := doReq(owner.ID, http.MethodPost, "/api/pods/"+pod.ID+"/bash-approval-policy/test", string(body))
			got := "refuse"
			if rec.Code == http.StatusOK {
				var d bashgate.Decision
				_ = json.Unmarshal(rec.Body.Bytes(), &d)
				got = string(d.Action)
			}
			if got != want {
				t.Errorf("%s %q: %d %s, want %s", mode, path, rec.Code, rec.Body.String(), want)
			}
		}
	}

	// 4. Create a pending approval and test GET /api/bots/{id}/messages + POST /api/bots/{id}/approvals/{aid} authz.
	exp := time.Now().UTC().Add(time.Hour)
	apr, err := st.CreateBashApproval(ctx, model.BashApproval{
		PodID: pod.ID, BotID: bot.ID, ToolCallID: "call-1",
		Payload: model.BashApprovalPayload{
			Tool:                  model.BashApprovalToolBash,
			Command:               "rm -rf /workspace/build",
			Cwd:                   "/workspace",
			Mode:                  model.BashApprovalModeRules,
			MatchedRuleIndex:      0,
			MatchedRulePattern:    "rm -rf *",
			SuggestedAllowPattern: "rm -rf /workspace/build",
			CanAlwaysAllow:        true,
			WakeSource:            model.BashApprovalWakeSource{EventType: model.EventUserMessage, Sender: "owner", HumanStarted: true},
		},
		ExpiresAt: &exp,
	})
	if err != nil {
		t.Fatalf("CreateBashApproval: %v", err)
	}

	// Outsider cannot read messages or see approval.
	if rec := doReq(outsider.ID, http.MethodGet, "/api/bots/"+bot.ID+"/messages", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("outsider GET messages = %d, want 404", rec.Code)
	}
	// Viewer CAN read messages and sees pending_approvals, CANNOT answer.
	recMsgs := doReq(viewer.ID, http.MethodGet, "/api/bots/"+bot.ID+"/messages", "")
	if recMsgs.Code != http.StatusOK {
		t.Fatalf("viewer GET messages = %d, want 200", recMsgs.Code)
	}
	var thread model.ThreadResponse
	_ = json.Unmarshal(recMsgs.Body.Bytes(), &thread)
	if len(thread.PendingApprovals) != 1 || thread.PendingApprovals[0].ID != apr.ID {
		t.Fatalf("ThreadResponse.PendingApprovals = %+v, want [%s]", thread.PendingApprovals, apr.ID)
	}
	if rec := doReq(viewer.ID, http.MethodPost, "/api/bots/"+bot.ID+"/approvals/"+apr.ID, `{"decision":"approve"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("viewer answer = %d, want 404 (owner-only)", rec.Code)
	}
	// Editor CANNOT answer (Pod-owner only in this version, ruling g).
	if rec := doReq(editor.ID, http.MethodPost, "/api/bots/"+bot.ID+"/approvals/"+apr.ID, `{"decision":"approve"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("editor approve = %d, want 404 (owner-only)", rec.Code)
	}
	if rec := doReq(editor.ID, http.MethodPost, "/api/bots/"+bot.ID+"/approvals/"+apr.ID, `{"decision":"deny"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("editor deny = %d, want 404 (owner-only)", rec.Code)
	}
	// Wrong hash -> 409 Conflict.
	if rec := doReq(owner.ID, http.MethodPost, "/api/bots/"+bot.ID+"/approvals/"+apr.ID, `{"decision":"approve","command_sha256":"bad"}`); rec.Code != http.StatusConflict {
		t.Fatalf("wrong hash approve = %d, want 409", rec.Code)
	}
	// Owner approves with always_allow -> 200 OK, inserts allow rule ABOVE ask rule 0!
	recApprove := doReq(owner.ID, http.MethodPost, "/api/bots/"+bot.ID+"/approvals/"+apr.ID,
		`{"decision":"approve","always_allow":true,"always_allow_pattern":"rm -rf /workspace/build","command_sha256":"`+apr.CommandSHA256+`"}`)
	if recApprove.Code != http.StatusOK {
		t.Fatalf("owner approve always_allow = %d (%s), want 200", recApprove.Code, recApprove.Body.String())
	}
	var aprResp model.BashApprovalActionResponse
	_ = json.Unmarshal(recApprove.Body.Bytes(), &aprResp)
	if aprResp.Policy == nil || len(aprResp.Policy.Rules) != 2 || aprResp.Policy.Rules[0].Action != model.BashApprovalActionAllow {
		t.Fatalf("expected allow rule inserted at index 0, got %+v", aprResp.Policy)
	}
	// Duplicate answer -> 409 Conflict.
	if rec := doReq(owner.ID, http.MethodPost, "/api/bots/"+bot.ID+"/approvals/"+apr.ID, `{"decision":"deny"}`); rec.Code != http.StatusConflict {
		t.Fatalf("duplicate answer = %d, want 409", rec.Code)
	}

	// 5. Deny works even when bot has NO working LLM configured!
	botNoLLM, _ := st.CreateBot(ctx, model.Bot{ID: "bot-nollm", PodID: pod.ID, Name: "nollm"})
	_ = st.SetUserDefaultLLMModel(ctx, owner.ID, "")
	aprDeny, _ := st.CreateBashApproval(ctx, model.BashApproval{
		PodID: pod.ID, BotID: botNoLLM.ID,
		Payload:   model.BashApprovalPayload{Tool: "bash", Command: "rm -rf /", Cwd: "/workspace", Mode: "rules"},
		ExpiresAt: &exp,
	})
	if rec := doReq(owner.ID, http.MethodPost, "/api/bots/"+botNoLLM.ID+"/approvals/"+aprDeny.ID, `{"decision":"deny","reason":"no"}`); rec.Code != http.StatusOK {
		t.Fatalf("deny without LLM = %d (%s), want 200", rec.Code, rec.Body.String())
	}

	// 6. Archiving bot cancels pending approvals cleanly.
	aprArch, _ := st.CreateBashApproval(ctx, model.BashApproval{
		PodID: pod.ID, BotID: botNoLLM.ID,
		Payload:   model.BashApprovalPayload{Tool: "bash", Command: "rm -rf /", Cwd: "/workspace", Mode: "rules"},
		ExpiresAt: &exp,
	})
	if rec := doReq(owner.ID, http.MethodPost, "/api/bots/"+botNoLLM.ID+"/archive", `{"archived":true}`); rec.Code != http.StatusOK {
		t.Fatalf("archive bot = %d, want 200", rec.Code)
	}
	gotArch, _ := st.GetBashApproval(ctx, aprArch.ID)
	if gotArch.Status != model.BashApprovalStatusCancelled {
		t.Fatalf("approval after archive = %q, want cancelled", gotArch.Status)
	}
	if rec := doReq(owner.ID, http.MethodPost, "/api/bots/"+botNoLLM.ID+"/approvals/"+aprArch.ID, `{"decision":"deny"}`); rec.Code != http.StatusConflict {
		t.Fatalf("answer on archived bot = %d, want 409", rec.Code)
	}

	// 7. Encrypted locked Pod: pending_approval_count visible at Pod level with ZERO command text;
	// messages, policy PUT, and approval POST return 423 Locked!
	dek := make([]byte, 32)
	for i := range dek {
		dek[i] = byte(i + 1)
	}
	encPod, _ := st.CreatePod(ctx, model.Pod{ID: "enc-p", OwnerUserID: owner.ID, CreatedBy: owner.ID, Slug: "encp", Encrypted: true})
	vt.UnlockPodWithDEK(encPod, dek)
	encBot, _ := st.CreateBot(ctx, model.Bot{ID: "enc-b", PodID: encPod.ID, Name: "secretbot"})
	encApr, err := st.CreateBashApproval(ctx, model.BashApproval{
		PodID: encPod.ID, BotID: encBot.ID,
		Payload:   model.BashApprovalPayload{Tool: "bash", Command: "rm -rf /workspace/top-secret-file", Cwd: "/workspace", Mode: "all"},
		ExpiresAt: &exp,
	})
	if err != nil {
		t.Fatalf("CreateBashApproval encrypted: %v", err)
	}
	vt.LockPod(encPod.ID)

	recPods := doReq(owner.ID, http.MethodGet, "/api/pods", "")
	if recPods.Code != http.StatusOK {
		t.Fatalf("GET /api/pods = %d", recPods.Code)
	}
	if strings.Contains(recPods.Body.String(), "top-secret-file") || strings.Contains(recPods.Body.String(), "secretbot") {
		t.Fatalf("GET /api/pods leaked encrypted content while locked: %s", recPods.Body.String())
	}
	var podList []model.PodWithDetails
	_ = json.Unmarshal(recPods.Body.Bytes(), &podList)
	foundEnc := false
	for _, p := range podList {
		if p.ID == encPod.ID {
			foundEnc = true
			if p.PendingApprovalCount != 1 || len(p.Bots) != 0 || p.BashApprovalPolicy != nil {
				t.Fatalf("locked encrypted pod summary = (count=%d, bots=%d, pol=%v), want (1, 0, nil)",
					p.PendingApprovalCount, len(p.Bots), p.BashApprovalPolicy)
			}
		}
	}
	if !foundEnc {
		t.Fatalf("encrypted pod missing from GET /api/pods")
	}

	if rec := doReq(owner.ID, http.MethodPut, "/api/pods/"+encPod.ID+"/bash-approval-policy", validPolicy); rec.Code != http.StatusLocked {
		t.Fatalf("locked policy PUT = %d, want 423", rec.Code)
	}
	if rec := doReq(owner.ID, http.MethodPost, "/api/bots/"+encBot.ID+"/approvals/"+encApr.ID, `{"decision":"deny"}`); rec.Code != http.StatusLocked {
		t.Fatalf("locked approval POST = %d, want 423", rec.Code)
	}
	if rec := doReq(owner.ID, http.MethodGet, "/api/bots/"+encBot.ID+"/messages", ""); rec.Code != http.StatusLocked {
		t.Fatalf("locked messages GET = %d, want 423", rec.Code)
	}
}
