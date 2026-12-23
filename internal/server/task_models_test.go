package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/llm"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/vault"
	"github.com/EnigmaCurry/ratchet/internal/voicestyle"
)

func setupTaskModelsServerFixture(t *testing.T) (*Server, *store.SQLiteStore, *llm.Router, *vault.Vault, model.User, model.User, func(username, method, path string, body any) *httptest.ResponseRecorder) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "srv-tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sealer := secrets.NewFileSealer(filepath.Join(tmp, "secrets.key"))
	v := vault.New()
	cfg := config.Config{DataDir: filepath.Join(tmp, "data"), BlobsDir: filepath.Join(tmp, "blobs"), DefaultContextTokens: 65536}
	router := llm.NewRouter(st, sealer, cfg)
	t.Cleanup(router.Close)

	admin, err := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	editor, err := st.CreateUser(ctx, model.User{ID: "u-editor", Username: "editor", Role: model.UserRoleUser})
	if err != nil {
		t.Fatal(err)
	}

	eng := actor.NewEngine(actor.Deps{
		Cfg:   cfg,
		Store: st,
		LLM:   router,
	})
	type userCtxKey struct{}
	srv := New(Deps{
		Cfg:       cfg,
		Store:     st,
		Actor:     eng,
		Vault:     v,
		Secrets:   sealer,
		LLM:       router,
		LLMRouter: router,
		UserFromContext: func(c context.Context) string {
			if s, ok := c.Value(userCtxKey{}).(string); ok && s != "" {
				return s
			}
			return admin.Username
		},
	})
	doReq := func(username, method, path string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req = req.WithContext(context.WithValue(req.Context(), userCtxKey{}, username))
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}
	return srv, st, router, v, admin, editor, doReq
}

func TestServerAccountLLMEndpointGroupAndNoLeakOnGrantedModels(t *testing.T) {
	ctx := context.Background()
	_, st, _, _, admin, editor, doReq := setupTaskModelsServerFixture(t)

	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "SecretEP-A", BaseURL: "http://127.0.0.1:19101/v1", Enabled: true})
	epB, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "SecretEP-B", BaseURL: "http://127.0.0.1:19102/v1", Enabled: true})
	mA1, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "a1", DisplayName: "A1", SupportsTools: true, Enabled: true})
	mA2, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "a2", DisplayName: "A2", SupportsTools: true, Enabled: true})
	mB1, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "b1", DisplayName: "B1", SupportsTools: true, Enabled: true})

	_, _ = st.GrantLLMModel(ctx, editor.ID, admin.ID, mA1.ID)
	_, _ = st.GrantLLMModel(ctx, editor.ID, admin.ID, mA2.ID)
	_, _ = st.GrantLLMModel(ctx, editor.ID, admin.ID, mB1.ID)

	rr := doReq(editor.Username, http.MethodGet, "/api/account/llm", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/account/llm = %d: %s", rr.Code, rr.Body.String())
	}
	raw := rr.Body.String()
	// Granted views must never leak real endpoint IDs, names, or base URLs!
	for _, secret := range []string{epA.ID, epB.ID, "SecretEP-A", "SecretEP-B", "19101", "19102"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("GET /api/account/llm leaked %q to grantee: %s", secret, raw)
		}
	}
	var resp accountLLMResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	byID := map[string]model.GrantedLLMModelView{}
	for _, g := range resp.GrantedModels {
		byID[g.ID] = g
	}
	if byID[mA1.ID].EndpointGroup == "" || byID[mA1.ID].EndpointGroup != byID[mA2.ID].EndpointGroup {
		t.Fatalf("expected mA1 and mA2 to share endpoint_group, got %+v vs %+v", byID[mA1.ID], byID[mA2.ID])
	}
	if byID[mB1.ID].EndpointGroup == "" || byID[mB1.ID].EndpointGroup == byID[mA1.ID].EndpointGroup {
		t.Fatalf("expected mB1 to have distinct endpoint_group from mA1, got %+v vs %+v", byID[mB1.ID], byID[mA1.ID])
	}
}

func TestServerTaskModelValidationEncryptedPodConfirmationAndImmutability(t *testing.T) {
	ctx := context.Background()
	_, st, _, v, admin, editor, doReq := setupTaskModelsServerFixture(t)

	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-A", BaseURL: "http://127.0.0.1:19201/v1", Enabled: true})
	epB, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-B", BaseURL: "http://127.0.0.1:19202/v1", Enabled: true})
	mA, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-a", DisplayName: "Model A", SupportsTools: true, Enabled: true})
	mA2, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-a2", DisplayName: "Model A2", SupportsTools: true, Enabled: true})
	mB, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "m-b", DisplayName: "Model B", SupportsTools: true, Enabled: true})
	mNoTools, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-notools", DisplayName: "NoTools", SupportsTools: false, Enabled: true})
	mDisabled, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-disabled", DisplayName: "Disabled", SupportsTools: true, Enabled: false})
	mPrivateAdmin, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-priv", DisplayName: "PrivateAdmin", SupportsTools: true, Enabled: true})

	// Grant mA and mB to editor, but NOT mPrivateAdmin.
	_, _ = st.GrantLLMModel(ctx, editor.ID, admin.ID, mA.ID)
	_, _ = st.GrantLLMModel(ctx, editor.ID, admin.ID, mB.ID)

	// Create an encrypted Pod owned by admin, unlocked in vault, with editor as collaborator.
	pod, err := st.CreatePod(ctx, model.Pod{ID: "pod-enc", Slug: "enc", OwnerUserID: admin.ID, CreatedBy: admin.ID, Encrypted: true})
	if err != nil {
		t.Fatal(err)
	}
	v.UnlockPodWithDEK(pod, bytes.Repeat([]byte{0x42}, 32))
	if err := st.SetPodMember(ctx, pod.ID, editor.ID, model.PodRoleEditor); err != nil {
		t.Fatal(err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "coder", LLMModelID: mA.ID})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Reject non-tool-capable, disabled, and nonexistent task_llm_model_id.
	for _, bad := range []struct {
		name string
		id   string
	}{
		{"no-tools", mNoTools.ID},
		{"disabled", mDisabled.ID},
		{"unknown", "does-not-exist"},
	} {
		rr := doReq(admin.Username, http.MethodPut, "/api/bots/"+bot.ID, map[string]any{"task_llm_model_id": bad.id})
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("PUT bot task_llm_model_id (%s) = %d, want 400: %s", bad.name, rr.Code, rr.Body.String())
		}
	}

	// 2. Non-owner editor CANNOT pick admin's private ungranted model (even though admin owns the Pod).
	rr := doReq(editor.Username, http.MethodPut, "/api/bots/"+bot.ID, map[string]any{"task_llm_model_id": mPrivateAdmin.ID})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("editor setting ungranted model = %d, want 400: %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "PrivateAdmin") || strings.Contains(rr.Body.String(), "m-priv") {
		t.Fatalf("error leaked inaccessible model details: %s", rr.Body.String())
	}

	// 3. Same-endpoint task_llm_model_id on encrypted Pod succeeds WITHOUT confirmation.
	rr = doReq(admin.Username, http.MethodPut, "/api/bots/"+bot.ID, map[string]any{"task_llm_model_id": mA2.ID})
	if rr.Code != http.StatusOK {
		t.Fatalf("same-endpoint task_llm_model_id = %d, want 200: %s", rr.Code, rr.Body.String())
	}

	// 4. Cross-endpoint task_llm_model_id on encrypted Pod returns 409 without confirm_cross_endpoint.
	rr = doReq(admin.Username, http.MethodPut, "/api/bots/"+bot.ID, map[string]any{"task_llm_model_id": mB.ID})
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "cross_endpoint_confirmation_required") {
		t.Fatalf("cross-endpoint without confirm = %d (%s), want 409 cross_endpoint_confirmation_required", rr.Code, rr.Body.String())
	}
	// With confirm_cross_endpoint: true -> succeeds 200!
	rr = doReq(admin.Username, http.MethodPut, "/api/bots/"+bot.ID, map[string]any{
		"task_llm_model_id":      mB.ID,
		"confirm_cross_endpoint": true,
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("cross-endpoint with confirm = %d, want 200: %s", rr.Code, rr.Body.String())
	}

	// 5. Unrelated PUT (display_name) must NOT re-prompt on encrypted Pod!
	rr = doReq(admin.Username, http.MethodPut, "/api/bots/"+bot.ID, map[string]any{"display_name": "Coder Pro"})
	if rr.Code != http.StatusOK {
		t.Fatalf("unrelated PUT after cross-endpoint save = %d, want 200: %s", rr.Code, rr.Body.String())
	}

	// 6. Enabling task_share_parent_context on encrypted Pod requires confirm_cross_endpoint.
	rr = doReq(admin.Username, http.MethodPut, "/api/bots/"+bot.ID, map[string]any{"task_share_parent_context": true})
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "cross_endpoint_confirmation_required") {
		t.Fatalf("enable share without confirm = %d (%s), want 409", rr.Code, rr.Body.String())
	}
	rr = doReq(admin.Username, http.MethodPut, "/api/bots/"+bot.ID, map[string]any{
		"task_share_parent_context": true,
		"confirm_cross_endpoint":    true,
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("enable share with confirm = %d, want 200: %s", rr.Code, rr.Body.String())
	}

	// 7. POST /api/bots/{id}/tasks with explicit llm_model_id:
	//    - non-tool model -> 400
	rr = doReq(admin.Username, http.MethodPost, "/api/bots/"+bot.ID+"/tasks", map[string]any{"title": "Bad", "llm_model_id": mNoTools.ID})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("POST task with non-tool model = %d, want 400", rr.Code)
	}
	//    - cross-endpoint on encrypted Pod without confirm -> 409
	rr = doReq(admin.Username, http.MethodPost, "/api/bots/"+bot.ID+"/tasks", map[string]any{"title": "Cross", "llm_model_id": mB.ID})
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "cross_endpoint_confirmation_required") {
		t.Fatalf("POST task cross-endpoint without confirm = %d (%s), want 409", rr.Code, rr.Body.String())
	}
	//    - cross-endpoint with confirm -> 201 and stores llm_model_id!
	rr = doReq(admin.Username, http.MethodPost, "/api/bots/"+bot.ID+"/tasks", map[string]any{
		"title":                  "Cross OK",
		"llm_model_id":           mB.ID,
		"confirm_cross_endpoint": true,
	})
	if rr.Code != http.StatusCreated {
		t.Fatalf("POST task cross-endpoint with confirm = %d, want 201: %s", rr.Code, rr.Body.String())
	}
	var createdTask model.Bot
	if err := json.Unmarshal(rr.Body.Bytes(), &createdTask); err != nil {
		t.Fatal(err)
	}
	if createdTask.LLMModelID != mB.ID {
		t.Fatalf("created task llm_model_id = %q, want %q", createdTask.LLMModelID, mB.ID)
	}

	// 8. PUT /api/bots/{taskID} rejects llm_model_id mutation with 400 (fixed for life).
	rr = doReq(admin.Username, http.MethodPut, "/api/bots/"+createdTask.ID, map[string]any{"llm_model_id": mA.ID})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("PUT task llm_model_id = %d, want 400: %s", rr.Code, rr.Body.String())
	}
}

func TestServerTTSSummaryForTaskUsesTaskModelAndAttributesUsage(t *testing.T) {
	ctx := context.Background()
	srv, st, router, _, admin, _, _ := setupTaskModelsServerFixture(t)

	var callsA, callsB atomic.Int32
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callsA.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"Spoken from A.\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":40,\"completion_tokens\":8}}\n\ndata: [DONE]\n\n"))
	}))
	t.Cleanup(srvA.Close)
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callsB.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"Spoken from B.\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":55,\"completion_tokens\":9}}\n\ndata: [DONE]\n\n"))
	}))
	t.Cleanup(srvB.Close)

	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-A", BaseURL: srvA.URL + "/v1", Enabled: true})
	epB, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-B", BaseURL: srvB.URL + "/v1", Enabled: true})
	mA, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-a", SupportsTools: true, Enabled: true})
	mB, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "m-b", SupportsTools: true, Enabled: true})

	pod, _ := st.CreatePod(ctx, model.Pod{Slug: "work", OwnerUserID: admin.ID, CreatedBy: admin.ID})
	parent, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "coder", LLMModelID: mA.ID, TaskLLMModelID: mB.ID})
	task, _ := st.CreateTask(ctx, model.Bot{PodID: pod.ID, ParentBotID: parent.ID, TaskTitle: "Voice task"})

	longMsg := model.Message{
		BotID:   task.ID,
		PodID:   pod.ID,
		Seq:     1,
		Role:    "assistant",
		Content: "## Build Report\n\n" + strings.Repeat("Detailed technical build log output and verification notes. ", 30),
	}
	spoken, err := srv.summarizeMessageForSpeech(ctx, pod, task, voicestyle.Resolve(voicestyle.Default, ""), longMsg)
	if err != nil {
		t.Fatalf("summarizeForTTS: %v", err)
	}
	if !strings.Contains(spoken, "Spoken from B") {
		t.Fatalf("expected spoken summary from task model B, got %q (callsA=%d callsB=%d)", spoken, callsA.Load(), callsB.Load())
	}
	if callsA.Load() != 0 || callsB.Load() != 1 {
		t.Fatalf("expected callsA=0 callsB=1, got A=%d B=%d", callsA.Load(), callsB.Load())
	}
	if err := router.FlushUsage(ctx); err != nil {
		t.Fatal(err)
	}
	rep, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: admin.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.ByModel) != 1 || rep.ByModel[0].LLMModelID != mB.ID {
		t.Fatalf("expected tts_text usage attributed to mB, got %+v", rep.ByModel)
	}
	if len(rep.ByPurpose) != 1 || rep.ByPurpose[0].Purpose != model.UsagePurposeTTSText {
		t.Fatalf("expected purpose=tts_text, got %+v", rep.ByPurpose)
	}
	if len(rep.ByBot) != 1 || rep.ByBot[0].BotID != parent.ID {
		t.Fatalf("expected bot_id=parent.ID, got %+v", rep.ByBot)
	}
}

// A task holding parent context stays on its own model when that is on the
// account default's endpoint, even while the default is disabled. The UI
// decides the same from default_endpoint_group (isBotChatBlocked).
func TestServerDefaultEndpointGroupOfDisabledDefault(t *testing.T) {
	ctx := context.Background()
	_, st, router, _, admin, _, doReq := setupTaskModelsServerFixture(t)

	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "A", BaseURL: "http://127.0.0.1:19301/v1", Enabled: true})
	epB, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "B", BaseURL: "http://127.0.0.1:19302/v1", Enabled: true})
	def, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "def", SupportsTools: true, Enabled: true})
	same, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "same", SupportsTools: true, Enabled: true})
	other, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "other", SupportsTools: true, Enabled: true})
	account := func() (accountLLMResponse, map[string]string) {
		t.Helper()
		rr := doReq(admin.Username, http.MethodGet, "/api/account/llm", nil)
		var resp accountLLMResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("GET /api/account/llm = %d: %v", rr.Code, err)
		}
		groups := map[string]string{}
		for _, m := range resp.Models {
			groups[m.ID] = m.EndpointGroup
		}
		return resp, groups
	}
	if resp, _ := account(); resp.DefaultEndpointGroup != "" {
		t.Fatalf("no default: default_endpoint_group = %q, want empty", resp.DefaultEndpointGroup)
	}
	if err := st.SetUserDefaultLLMModel(ctx, admin.ID, def.ID); err != nil {
		t.Fatal(err)
	}
	def.Enabled = false
	if _, err := st.UpdateLLMModel(ctx, def); err != nil {
		t.Fatal(err)
	}
	resp, groups := account()
	if resp.LLMReady || resp.DefaultLLMModelID != "" {
		t.Fatalf("disabled default reported usable: %+v", resp)
	}

	pod, err := st.CreatePod(ctx, model.Pod{Slug: "held", OwnerUserID: admin.ID, CreatedBy: admin.ID})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "parent"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		pinned  string
		refused bool
	}{{same.ID, false}, {other.ID, true}} {
		task := model.Bot{ID: "held-task", PodID: pod.ID, Kind: model.BotKindTask, ParentBotID: parent.ID, LLMModelID: tc.pinned, HoldsParentContext: true}
		_, err := router.ResolveBotModel(ctx, pod, task, "chat")
		if refused := errors.Is(err, model.ErrNoLLMConfigured); refused != tc.refused || (err != nil && !refused) {
			t.Fatalf("router refused=%v (%v), want %v", refused, err, tc.refused)
		}
		if crossUI := groups[tc.pinned] != resp.DefaultEndpointGroup; resp.DefaultEndpointGroup == "" || crossUI != tc.refused {
			t.Fatalf("default_endpoint_group = %q, task model's = %q, router refused=%v", resp.DefaultEndpointGroup, groups[tc.pinned], tc.refused)
		}
	}
}
