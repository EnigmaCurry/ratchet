package server_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/ui"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

func TestResolveToolErrorEndpoint(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "resolve-endpoint.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	vt := vault.New()
	hub := &fakeHub{}
	cfg := config.Config{
		AuthMode:             "proxy",
		AuthUserHeader:       "X-Forwarded-User",
		OwnerUser:            "owner@example.com",
		DataDir:              filepath.Join(tmp, "data"),
		BlobsDir:             filepath.Join(tmp, "blobs"),
		LLMDefaultModel:      "llm-default",
		DefaultContextTokens: 4096,
		MaxBotHops:           12,
	}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         newFakeSandbox(),
		Actor:           &fakeActor{st: st},
		Hub:             hub,
		Vault:           vt,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})

	doAs := func(user, method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if user != "" {
			req.Header.Set("X-Forwarded-User", user)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Provision tenant users: owner, editor on podA, viewer on podA, and outsider.
	owner, err := st.EnsureUser(ctx, "u-owner", "owner@example.com", model.UserRoleUser)
	if err != nil {
		t.Fatalf("EnsureUser owner: %v", err)
	}
	editor, err := st.EnsureUser(ctx, "u-editor", "editor@example.com", model.UserRoleUser)
	if err != nil {
		t.Fatalf("EnsureUser editor: %v", err)
	}
	viewer, err := st.EnsureUser(ctx, "u-viewer", "viewer@example.com", model.UserRoleUser)
	if err != nil {
		t.Fatalf("EnsureUser viewer: %v", err)
	}
	if _, err := st.EnsureUser(ctx, "u-outsider", "outsider@example.com", model.UserRoleUser); err != nil {
		t.Fatalf("EnsureUser outsider: %v", err)
	}

	podA, err := st.CreatePod(ctx, model.Pod{
		Slug:        "pod-a",
		DisplayName: "Pod A",
		OwnerUserID: owner.ID,
		CreatedBy:   owner.Username,
	})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	if err := st.SetPodMember(ctx, podA.ID, owner.ID, model.PodRoleOwner); err != nil {
		t.Fatalf("SetPodMember owner: %v", err)
	}
	if err := st.SetPodMember(ctx, podA.ID, editor.ID, model.PodRoleEditor); err != nil {
		t.Fatalf("SetPodMember editor: %v", err)
	}
	if err := st.SetPodMember(ctx, podA.ID, viewer.ID, model.PodRoleViewer); err != nil {
		t.Fatalf("SetPodMember viewer: %v", err)
	}

	botA, err := st.CreateBot(ctx, model.Bot{PodID: podA.ID, Name: "alpha", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot A: %v", err)
	}
	botB, err := st.CreateBot(ctx, model.Bot{PodID: podA.ID, Name: "beta", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot B: %v", err)
	}
	taskA, err := st.CreateTask(ctx, model.Bot{
		ParentBotID:     botA.ID,
		TaskTitle:       "Investigate build",
		TaskDescription: "Fix failing compile",
		TaskOrigin:      model.TaskOriginUser,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	// Seed tool messages with tricky provider tool_call_id characters ('/', ':').
	trickyCallID := "toolu_01/provider:call:alpha#1"
	failMsg, err := st.AppendMessage(ctx, model.Message{
		BotID:      botA.ID,
		PodID:      podA.ID,
		Role:       "tool",
		EventType:  model.EventToolResult,
		Content:    "exit_code: 127\njq: command not found\n",
		ToolCallID: trickyCallID,
	})
	if err != nil {
		t.Fatalf("AppendMessage failMsg: %v", err)
	}
	customFailMsg, err := st.AppendMessage(ctx, model.Message{
		BotID:      botA.ID,
		PodID:      podA.ID,
		Role:       "tool",
		EventType:  model.EventToolResult,
		Content:    "error: connection refused on 127.0.0.1:5432",
		ToolCallID: "call/pg:err",
	})
	if err != nil {
		t.Fatalf("AppendMessage customFailMsg: %v", err)
	}
	okToolMsg, err := st.AppendMessage(ctx, model.Message{
		BotID:      botA.ID,
		PodID:      podA.ID,
		Role:       "tool",
		EventType:  model.EventToolResult,
		Content:    "exit_code: 0\nbuild succeeded\n",
		ToolCallID: "call_ok_0",
	})
	if err != nil {
		t.Fatalf("AppendMessage okToolMsg: %v", err)
	}
	if _, err := st.AppendMessage(ctx, model.Message{
		BotID:      botA.ID,
		PodID:      podA.ID,
		Role:       "tool",
		EventType:  model.EventInterviewPrompt,
		Content:    `{"id":"iv-1","questions":[{"id":"q1","question":"Pick?"}]}`,
		ToolCallID: "call_iv_1",
	}); err != nil {
		t.Fatalf("AppendMessage interview: %v", err)
	}
	if _, err := st.AppendMessage(ctx, model.Message{
		BotID:      botA.ID,
		PodID:      podA.ID,
		Role:       "user",
		EventType:  model.EventUserMessage,
		Content:    "error: user text is not a tool result",
		ToolCallID: "call_user_row",
	}); err != nil {
		t.Fatalf("AppendMessage user row: %v", err)
	}
	taskFailMsg, err := st.AppendMessage(ctx, model.Message{
		BotID:      taskA.ID,
		PodID:      podA.ID,
		Role:       "tool",
		EventType:  model.EventToolResult,
		Content:    "error: missing test fixture",
		ToolCallID: "task/call:err:1",
	})
	if err != nil {
		t.Fatalf("AppendMessage taskFailMsg: %v", err)
	}

	// 1. Unauthorized cross-tenant user and read-only viewer member must be rejected
	// (404 to prevent existence probing), leaving messages unresolved and emitting zero SSE events.
	for _, who := range []string{"outsider@example.com", "viewer@example.com"} {
		rec := doAs(who, http.MethodPost, "/api/bots/"+botA.ID+"/resolve-tool-error",
			fmt.Sprintf(`{"tool_call_id":%q}`, trickyCallID))
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusForbidden {
			t.Fatalf("user %s got status %d, want 404/403: %s", who, rec.Code, rec.Body.String())
		}
	}
	if len(hub.events()) != 0 {
		t.Fatalf("unexpected SSE broadcast on unauthorized call: %+v", hub.events())
	}

	// 2. Validation errors: empty tool_call_id, malformed JSON, non-error tool result,
	// non-EventToolResult tool row, non-tool role row (400), and missing/cross-bot tool_call_id (404).
	for _, bad := range []struct {
		name string
		bot  string
		body string
		want int
	}{
		{"empty body", botA.ID, ``, http.StatusBadRequest},
		{"malformed json", botA.ID, `{bad`, http.StatusBadRequest},
		{"missing tool_call_id", botA.ID, `{"resolution":"ok"}`, http.StatusBadRequest},
		{"whitespace tool_call_id", botA.ID, `{"tool_call_id":"   "}`, http.StatusBadRequest},
		{"non-error bash exit 0", botA.ID, fmt.Sprintf(`{"tool_call_id":%q}`, okToolMsg.ToolCallID), http.StatusBadRequest},
		{"interview prompt tool row", botA.ID, `{"tool_call_id":"call_iv_1"}`, http.StatusBadRequest},
		{"non-tool user row", botA.ID, `{"tool_call_id":"call_user_row"}`, http.StatusBadRequest},
		{"unknown tool_call_id", botA.ID, `{"tool_call_id":"call_does_not_exist"}`, http.StatusNotFound},
		{"cross-bot tool_call_id", botB.ID, fmt.Sprintf(`{"tool_call_id":%q}`, trickyCallID), http.StatusNotFound},
		{"parent cannot resolve child task call", botA.ID, `{"tool_call_id":"task/call:err:1"}`, http.StatusNotFound},
		{"task cannot resolve parent call", taskA.ID, fmt.Sprintf(`{"tool_call_id":%q}`, trickyCallID), http.StatusNotFound},
		{"unknown bot id", "bot-missing-xyz", `{"tool_call_id":"call_1"}`, http.StatusNotFound},
	} {
		rec := doAs(owner.Username, http.MethodPost, "/api/bots/"+bad.bot+"/resolve-tool-error", bad.body)
		if rec.Code != bad.want {
			t.Fatalf("%s: status = %d, want %d (body: %s)", bad.name, rec.Code, bad.want, rec.Body.String())
		}
	}
	if len(hub.events()) != 0 {
		t.Fatalf("unexpected SSE broadcast on validation rejections: %+v", hub.events())
	}

	// 3. Happy path (default resolution on botA with '/' and ':' in tool_call_id).
	rec := doAs(owner.Username, http.MethodPost, "/api/bots/"+botA.ID+"/resolve-tool-error",
		fmt.Sprintf(`{"tool_call_id":%q}`, trickyCallID))
	if rec.Code != http.StatusOK {
		t.Fatalf("resolve default = %d: %s", rec.Code, rec.Body.String())
	}
	var gotMsg model.Message
	if err := json.Unmarshal(rec.Body.Bytes(), &gotMsg); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if gotMsg.Seq != failMsg.Seq || gotMsg.BotID != botA.ID || gotMsg.PodID != podA.ID ||
		gotMsg.ToolCallID != trickyCallID || !gotMsg.ToolErrorResolved ||
		gotMsg.ToolErrorResolution != model.DefaultUserToolErrorResolution {
		t.Fatalf("unexpected resolved response: %+v", gotMsg)
	}

	// Verify exact message_updated SSE payload matches toolResolveToolError contract.
	evts := hub.events()
	if len(evts) != 1 {
		t.Fatalf("SSE events = %d, want 1: %+v", len(evts), evts)
	}
	if evts[0].Type != "message_updated" || evts[0].PodID != podA.ID || evts[0].BotID != botA.ID {
		t.Fatalf("SSE envelope mismatch: %+v", evts[0])
	}
	ssePayload, ok := evts[0].Payload.(model.Message)
	if !ok || ssePayload.Seq != failMsg.Seq || ssePayload.ToolCallID != trickyCallID ||
		!ssePayload.ToolErrorResolved || ssePayload.ToolErrorResolution != model.DefaultUserToolErrorResolution {
		t.Fatalf("SSE payload mismatch: %#v", evts[0].Payload)
	}

	// 4. Idempotent re-resolve returns 200 OK and supports updating/capping custom resolution.
	recIdem := doAs(editor.Username, http.MethodPost, "/api/bots/"+botA.ID+"/resolve-tool-error",
		fmt.Sprintf(`{"tool_call_id":%q}`, trickyCallID))
	if recIdem.Code != http.StatusOK {
		t.Fatalf("idempotent re-resolve = %d: %s", recIdem.Code, recIdem.Body.String())
	}

	// Custom resolution + rune cap check on customFailMsg.
	overlongNote := "Fixed Postgres: " + strings.Repeat("✓", model.MaxToolErrorResolutionRunes+50)
	recCustom := doAs(editor.Username, http.MethodPost, "/api/bots/"+botA.ID+"/resolve-tool-error",
		fmt.Sprintf(`{"tool_call_id":%q,"resolution":%q}`, customFailMsg.ToolCallID, overlongNote))
	if recCustom.Code != http.StatusOK {
		t.Fatalf("custom resolve = %d: %s", recCustom.Code, recCustom.Body.String())
	}
	var gotCustom model.Message
	if err := json.Unmarshal(recCustom.Body.Bytes(), &gotCustom); err != nil {
		t.Fatalf("decode custom: %v", err)
	}
	if !gotCustom.ToolErrorResolved || !strings.HasPrefix(gotCustom.ToolErrorResolution, "Fixed Postgres: ") ||
		utf8.RuneCountInString(gotCustom.ToolErrorResolution) != model.MaxToolErrorResolutionRunes {
		t.Fatalf("custom capped resolution mismatch (len=%d): %q", utf8.RuneCountInString(gotCustom.ToolErrorResolution), gotCustom.ToolErrorResolution)
	}

	// 5. Nested child task resolution happy path + SSE broadcast with task's BotID.
	prevEventCount := len(hub.events())
	recTask := doAs(owner.Username, http.MethodPost, "/api/bots/"+taskA.ID+"/resolve-tool-error",
		`{"tool_call_id":"task/call:err:1","resolution":"Created fixture under /workspace/testdata"}`)
	if recTask.Code != http.StatusOK {
		t.Fatalf("task resolve = %d: %s", recTask.Code, recTask.Body.String())
	}
	var gotTaskMsg model.Message
	if err := json.Unmarshal(recTask.Body.Bytes(), &gotTaskMsg); err != nil {
		t.Fatalf("decode task response: %v", err)
	}
	if gotTaskMsg.Seq != taskFailMsg.Seq || gotTaskMsg.BotID != taskA.ID || !gotTaskMsg.ToolErrorResolved ||
		gotTaskMsg.ToolErrorResolution != "Created fixture under /workspace/testdata" {
		t.Fatalf("task resolved msg mismatch: %+v", gotTaskMsg)
	}
	afterTaskEvents := hub.events()
	if len(afterTaskEvents) != prevEventCount+1 || afterTaskEvents[prevEventCount].BotID != taskA.ID ||
		afterTaskEvents[prevEventCount].PodID != podA.ID || afterTaskEvents[prevEventCount].Type != "message_updated" {
		t.Fatalf("task SSE event mismatch: %+v", afterTaskEvents[prevEventCount:])
	}

	// 6. Encrypted Pod: locked 423 + unlocked DEK-sealed at-rest round-trip.
	encPod, err := st.CreatePod(ctx, model.Pod{
		Slug:            "enc-pod",
		DisplayName:     "Encrypted Pod",
		OwnerUserID:     owner.ID,
		CreatedBy:       owner.Username,
		Encrypted:       true,
		EncryptedDEK:    "sealed-dek",
		AutoLockSeconds: 43200,
	})
	if err != nil {
		t.Fatalf("CreatePod encrypted: %v", err)
	}
	if err := st.SetPodMember(ctx, encPod.ID, owner.ID, model.PodRoleOwner); err != nil {
		t.Fatalf("SetPodMember encPod: %v", err)
	}
	dek, err := vault.GenerateDEK()
	if err != nil {
		t.Fatalf("GenerateDEK: %v", err)
	}
	vt.UnlockPodWithDEK(encPod, dek)

	encBot, err := st.CreateBot(ctx, model.Bot{PodID: encPod.ID, Name: "vaultbot", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot encBot: %v", err)
	}
	encFailMsg, err := st.AppendMessage(ctx, model.Message{
		BotID:      encBot.ID,
		PodID:      encPod.ID,
		Role:       "tool",
		EventType:  model.EventToolResult,
		Content:    "error: missing secret /workspace/secrets/db.key",
		ToolCallID: "enc/call:1",
	})
	if err != nil {
		t.Fatalf("AppendMessage encFailMsg: %v", err)
	}

	// Lock the Pod: endpoint must reject with 423 Locked and emit no SSE event.
	vt.LockPod(encPod.ID)
	beforeLockEvts := len(hub.events())
	recLocked := doAs(owner.Username, http.MethodPost, "/api/bots/"+encBot.ID+"/resolve-tool-error",
		`{"tool_call_id":"enc/call:1","resolution":"should not seal while locked"}`)
	if recLocked.Code != http.StatusLocked {
		t.Fatalf("locked encrypted pod status = %d, want 423: %s", recLocked.Code, recLocked.Body.String())
	}
	if len(hub.events()) != beforeLockEvts {
		t.Fatalf("locked resolve emitted SSE event: %+v", hub.events()[beforeLockEvts:])
	}

	// Unlock and resolve: note must be DEK-sealed at rest under messages.tool_error_resolution
	// and decrypt cleanly via GET /api/bots/{botID}/messages.
	vt.UnlockPodWithDEK(encPod, dek)
	secretResolution := "Provisioned /workspace/secrets/db.key via request_secret_file"
	recUnlocked := doAs(owner.Username, http.MethodPost, "/api/bots/"+encBot.ID+"/resolve-tool-error",
		fmt.Sprintf(`{"tool_call_id":"enc/call:1","resolution":%q}`, secretResolution))
	if recUnlocked.Code != http.StatusOK {
		t.Fatalf("unlocked encrypted resolve = %d: %s", recUnlocked.Code, recUnlocked.Body.String())
	}

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("raw sql.Open: %v", err)
	}
	defer rawDB.Close()
	var rawResolved int
	var rawResolution string
	if err := rawDB.QueryRow(`SELECT tool_error_resolved, tool_error_resolution FROM messages WHERE seq = ?`, encFailMsg.Seq).Scan(&rawResolved, &rawResolution); err != nil {
		t.Fatalf("raw SELECT: %v", err)
	}
	if rawResolved != 1 {
		t.Fatalf("raw tool_error_resolved = %d, want 1", rawResolved)
	}
	if !vault.IsEncryptedPodText(rawResolution) || strings.Contains(rawResolution, "db.key") {
		t.Fatalf("tool_error_resolution not DEK-sealed at rest: %q", rawResolution)
	}
	if _, err := vault.OpenPodText(dek, encPod.ID, "messages.content", rawResolution); err == nil {
		t.Fatal("resolution ciphertext opened under wrong AAD scope messages.content")
	}
	if plain, err := vault.OpenPodText(dek, encPod.ID, "messages.tool_error_resolution", rawResolution); err != nil || plain != secretResolution {
		t.Fatalf("OpenPodText(messages.tool_error_resolution) = %q, %v", plain, err)
	}

	recList := doAs(owner.Username, http.MethodGet, "/api/bots/"+encBot.ID+"/messages", "")
	if recList.Code != http.StatusOK {
		t.Fatalf("GET encrypted messages = %d: %s", recList.Code, recList.Body.String())
	}
	var thread model.ThreadResponse
	if err := json.Unmarshal(recList.Body.Bytes(), &thread); err != nil {
		t.Fatalf("decode thread: %v", err)
	}
	if len(thread.Messages) != 1 || !thread.Messages[0].ToolErrorResolved || thread.Messages[0].ToolErrorResolution != secretResolution {
		t.Fatalf("decrypted thread messages mismatch: %+v", thread.Messages)
	}

	// 7. Concurrent race stress: 8 parallel idempotent resolve POSTs on encBot.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r := doAs(owner.Username, http.MethodPost, "/api/bots/"+encBot.ID+"/resolve-tool-error",
				fmt.Sprintf(`{"tool_call_id":"enc/call:1","resolution":"concurrent-%d"}`, idx))
			if r.Code != http.StatusOK {
				t.Errorf("concurrent resolve %d status = %d: %s", idx, r.Code, r.Body.String())
			}
		}(i)
	}
	wg.Wait()
}
