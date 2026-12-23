package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/compaction"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/llm"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

func setupBudgetServer(t *testing.T, onLLM http.HandlerFunc) (
	*server.Server, *store.SQLiteStore, *llm.Router, *actor.Engine,
	model.User, model.User, model.User, model.LLMModel, *atomic.Int32,
) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "srv-budget.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	owner, _ := st.CreateUser(ctx, model.User{ID: "u-owner", Username: "owner", DisplayName: "Owner Admin", Role: model.UserRoleAdmin, AllowPrivateLLMEndpoints: true})
	alice, _ := st.CreateUser(ctx, model.User{ID: "u-alice", Username: "alice", DisplayName: "Alice Grantee", Role: model.UserRoleUser})
	otherAdmin, _ := st.CreateUser(ctx, model.User{ID: "u-admin2", Username: "admin2", DisplayName: "Other Admin", Role: model.UserRoleAdmin})

	var hits atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if onLLM != nil {
			onLLM(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok-%d\"},\"finish_reason\":\"stop\"}]}\n\n", n)
		fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":600,\"completion_tokens\":500}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(stub.Close)

	sealer := secrets.NewFileSealer(filepath.Join(tmp, "secrets.key"))
	cfg := config.Config{DefaultContextTokens: 65536, CompactHighPct: 80, CompactLowPct: 50, MaxBotHops: 4}
	router := llm.NewRouter(st, sealer, cfg)
	t.Cleanup(router.Close)

	ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: owner.ID, Name: "Owner GPU", BaseURL: stub.URL + "/v1", Enabled: true})
	m, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: ep.ID, OwnerUserID: owner.ID, ModelID: "qwen-72b", DisplayName: "Owner Secret Qwen",
		MaxTokens: 256, SupportsTools: true, Enabled: true,
	})

	hub := actor.NewEventHub()
	sb := newFakeSandbox()
	eng := actor.NewEngine(actor.Deps{
		Cfg:       cfg,
		Store:     st,
		Sandbox:   sb,
		LLM:       router,
		Compactor: compaction.NewCompactor(st, router, 80, 50, 65536),
		Hub:       hub,
		Logs:      actor.NewLogBuffer(50, hub),
	})
	runCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(func() {
		cancel()
		eng.Wait()
	})
	if err := eng.Start(runCtx); err != nil {
		t.Fatalf("eng.Start: %v", err)
	}

	srv := server.New(server.Deps{
		Cfg:       cfg,
		Store:     st,
		Sandbox:   sb,
		Hub:       hub,
		Logs:      actor.NewLogBuffer(50, hub),
		Actor:     eng,
		Secrets:   sealer,
		LLM:       router,
		LLMRouter: router,
		UserFromContext: func(c context.Context) string {
			if v, ok := c.Value(testUserCtxKey{}).(string); ok {
				return v
			}
			return ""
		},
	})
	return srv, st, router, eng, owner, alice, otherAdmin, m, &hits
}

type testUserCtxKey struct{}

func doBudgetReq(t *testing.T, srv *server.Server, userID, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if userID != "" {
		req = req.WithContext(context.WithValue(req.Context(), testUserCtxKey{}, userID))
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func TestGrantBudgetAPIAuthzValidationAndOwnerSharedUsagePrivacy(t *testing.T) {
	ctx := context.Background()
	srv, st, _, _, owner, alice, otherAdmin, m, _ := setupBudgetServer(t, nil)

	// 1. Owner shares model with Alice with a 1000/day budget.
	rec := doBudgetReq(t, srv, owner.ID, http.MethodPost, "/api/account/llm/models/"+m.ID+"/grants", map[string]any{
		"user_id":       alice.ID,
		"token_limit":   1000,
		"budget_period": "day",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST grant with budget = %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Grantee (alice) and another admin (otherAdmin) MUST NOT raise or edit the budget.
	for _, attacker := range []string{alice.ID, otherAdmin.ID} {
		rec = doBudgetReq(t, srv, attacker, http.MethodPut, "/api/account/llm/models/"+m.ID+"/grants/"+alice.ID, map[string]any{
			"token_limit":   999999999,
			"budget_period": "month",
		})
		if rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound {
			t.Fatalf("attacker %s PUT grant budget = %d, want 403/404: %s", attacker, rec.Code, rec.Body.String())
		}
	}

	// 3. Invalid budget values rejected with 400.
	for _, bad := range []map[string]any{
		{"token_limit": -5, "budget_period": "day"},
		{"token_limit": 1000, "budget_period": "week"},
		{"token_limit": 1000, "budget_period": ""},
		{"token_limit": model.MaxGrantBudgetTokens + 1, "budget_period": "month"},
	} {
		rec = doBudgetReq(t, srv, owner.ID, http.MethodPut, "/api/account/llm/models/"+m.ID+"/grants/"+alice.ID, bad)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad budget %+v = %d, want 400: %s", bad, rec.Code, rec.Body.String())
		}
	}

	// 4. Insert usage for Alice (under a secret bot/pod name) and for Owner.
	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: alice.ID, CreatedBy: alice.ID, Slug: "alice-secret-pod", DisplayName: "Alice Secret Pod"})
	bot, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "alice-secret-bot", DisplayName: "Alice Secret Bot"})
	now := time.Now().UTC()
	today := now.Format("2006-01-02")
	_ = st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{
		{
			SpenderUserID: alice.ID, EndpointOwnerUserID: owner.ID, LLMModelID: m.ID,
			BotID: bot.ID, TaskID: "secret-task-99", Purpose: model.UsagePurposeTurn,
			PromptTokens: 600, CompletionTokens: 150, Day: today, CreatedAt: now,
		},
		{
			SpenderUserID: alice.ID, EndpointOwnerUserID: owner.ID, LLMModelID: m.ID,
			BotID: bot.ID, Purpose: model.UsagePurposeCompaction,
			PromptTokens: 100, CompletionTokens: 50, Day: today, CreatedAt: now,
		},
		// Owner's own spend must NOT show up in owner shared-usage view.
		{
			SpenderUserID: owner.ID, EndpointOwnerUserID: owner.ID, LLMModelID: m.ID,
			BotID: "owner-bot", Purpose: model.UsagePurposeTurn,
			PromptTokens: 9000, CompletionTokens: 1000, Day: today, CreatedAt: now,
		},
	})

	// 5. GET /api/account/llm for Alice shows her grant budget & current period spend (900 / 1000).
	rec = doBudgetReq(t, srv, alice.ID, http.MethodGet, "/api/account/llm", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/account/llm alice = %d: %s", rec.Code, rec.Body.String())
	}
	var accResp struct {
		GrantedModels []model.GrantedLLMModelView `json:"granted_models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &accResp); err != nil {
		t.Fatalf("unmarshal account llm: %v", err)
	}
	if len(accResp.GrantedModels) != 1 || accResp.GrantedModels[0].TokenLimit != 1000 || accResp.GrantedModels[0].PeriodUsedTokens != 900 {
		t.Fatalf("alice granted model budget mismatch: %+v", accResp.GrantedModels)
	}

	// 6. GET /api/account/llm/shared-usage for Owner: shows Alice's 900 tokens split by purpose,
	// excludes Owner's 10000 tokens, and NEVER leaks bot ID, bot name, task ID, or Pod name!
	rec = doBudgetReq(t, srv, owner.ID, http.MethodGet, "/api/account/llm/shared-usage?range=30d", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET shared-usage owner = %d: %s", rec.Code, rec.Body.String())
	}
	rawBody := rec.Body.String()
	for _, forbidden := range []string{bot.ID, "alice-secret-bot", "Alice Secret Bot", "secret-task-99", pod.ID, "alice-secret-pod", "Alice Secret Pod", "owner-bot"} {
		if strings.Contains(rawBody, forbidden) {
			t.Fatalf("shared-usage leaked forbidden string %q: %s", forbidden, rawBody)
		}
	}
	var sharedResp model.AccountSharedLLMUsageResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &sharedResp); err != nil {
		t.Fatalf("unmarshal shared-usage: %v", err)
	}
	if sharedResp.Totals.TotalTokens != 900 || len(sharedResp.ByModel) != 1 || len(sharedResp.ByModel[0].Grantees) != 1 {
		t.Fatalf("unexpected shared-usage response: %+v", sharedResp)
	}
	gv := sharedResp.ByModel[0].Grantees[0]
	if gv.GranteeUsername != "alice" || !gv.GrantActive || gv.TokenLimit != 1000 || len(gv.ByPurpose) != 2 {
		t.Fatalf("unexpected grantee view: %+v", gv)
	}

	// 7. Alice calling shared-usage cannot see owner's models or anyone else's spend.
	rec = doBudgetReq(t, srv, alice.ID, http.MethodGet, "/api/account/llm/shared-usage?range=all&owner_user_id="+owner.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET shared-usage alice = %d", rec.Code)
	}
	var aliceShared model.AccountSharedLLMUsageResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &aliceShared)
	if aliceShared.Totals.Calls != 0 || len(aliceShared.ByModel) != 0 {
		t.Fatalf("expected empty shared-usage for non-owner, got %+v", aliceShared)
	}

	// 8. Revoking grant keeps shared-usage history with GrantActive=false.
	rec = doBudgetReq(t, srv, owner.ID, http.MethodDelete, "/api/account/llm/models/"+m.ID+"/grants/"+alice.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE grant = %d: %s", rec.Code, rec.Body.String())
	}
	rec = doBudgetReq(t, srv, owner.ID, http.MethodGet, "/api/account/llm/shared-usage?range=30d", nil)
	var afterRevoke model.AccountSharedLLMUsageResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &afterRevoke)
	if afterRevoke.Totals.TotalTokens != 900 || len(afterRevoke.ByModel) != 1 || afterRevoke.ByModel[0].Grantees[0].GrantActive {
		t.Fatalf("expected preserved history with GrantActive=false after revoke, got %+v", afterRevoke)
	}
}

func TestBudgetPauseHTTPThread429CollaboratorRedactionAndRaiseResume(t *testing.T) {
	ctx := context.Background()
	srv, st, _, _, owner, alice, collab, m, hits := setupBudgetServer(t, nil)

	_, _ = st.GrantLLMModel(ctx, alice.ID, owner.ID, m.ID)
	_, _ = st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, alice.ID, 1000, model.BudgetPeriodDay)
	_ = st.SetUserDefaultLLMModel(ctx, alice.ID, m.ID)

	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: alice.ID, CreatedBy: alice.ID, Slug: "alice-pod", DisplayName: "Alice Pod"})
	// Add collab as editor on Alice's Pod (collab does NOT have a grant on m).
	_ = st.SetPodMember(ctx, pod.ID, collab.ID, model.PodRoleEditor)
	bot, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "b1", DisplayName: "B1", LLMModelID: m.ID})

	// Turn 1 spends 1100 (> 1000).
	rec := doBudgetReq(t, srv, alice.ID, http.MethodPost, "/api/bots/"+bot.ID+"/messages", map[string]any{"content": "turn 1"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("turn 1 send = %d: %s", rec.Code, rec.Body.String())
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && hits.Load() < 1 {
		time.Sleep(10 * time.Millisecond)
	}
	for time.Now().Before(deadline) {
		b, _ := st.GetBot(ctx, bot.ID)
		if b.State == model.BotStateSleeping && hits.Load() == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Turn 2 triggers durable budget pause.
	rec = doBudgetReq(t, srv, alice.ID, http.MethodPost, "/api/bots/"+bot.ID+"/messages", map[string]any{"content": "turn 2"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("turn 2 send = %d: %s", rec.Code, rec.Body.String())
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if bp, _ := st.GetBotBudgetPause(ctx, bot.ID); bp != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// GET /api/bots/{botID}/messages for Alice resolves model_label = "Owner Secret Qwen".
	rec = doBudgetReq(t, srv, alice.ID, http.MethodGet, "/api/bots/"+bot.ID+"/messages", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET messages alice = %d: %s", rec.Code, rec.Body.String())
	}
	var aliceThread model.ThreadResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &aliceThread)
	if aliceThread.BudgetPause == nil || aliceThread.BudgetPause.ModelLabel != "Owner Secret Qwen" {
		t.Fatalf("alice budget_pause = %+v, want ModelLabel='Owner Secret Qwen'", aliceThread.BudgetPause)
	}

	// GET /api/bots/{botID}/messages for collab (no access to m) MUST NOT reveal "Owner Secret Qwen"!
	rec = doBudgetReq(t, srv, collab.ID, http.MethodGet, "/api/bots/"+bot.ID+"/messages", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET messages collab = %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "Owner Secret Qwen") {
		t.Fatalf("collab messages leaked private model name: %s", rec.Body.String())
	}
	var collabThread model.ThreadResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &collabThread)
	if collabThread.BudgetPause == nil || collabThread.BudgetPause.ModelLabel != "shared model" {
		t.Fatalf("collab budget_pause = %+v, want ModelLabel='shared model'", collabThread.BudgetPause)
	}

	// Sending a message while paused returns HTTP 429 fast-fail!
	rec = doBudgetReq(t, srv, alice.ID, http.MethodPost, "/api/bots/"+bot.ID+"/messages", map[string]any{"content": "fast fail"})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("POST message while paused = %d, want 429: %s", rec.Code, rec.Body.String())
	}

	// Raising budget via PUT /api/account/llm/models/{id}/grants/{userID} automatically resumes the bot!
	rec = doBudgetReq(t, srv, owner.ID, http.MethodPut, "/api/account/llm/models/"+m.ID+"/grants/"+alice.ID, map[string]any{
		"token_limit":   5000,
		"budget_period": "day",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT raise budget = %d: %s", rec.Code, rec.Body.String())
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && hits.Load() < 2 {
		time.Sleep(15 * time.Millisecond)
	}
	if hits.Load() < 2 {
		t.Fatalf("expected bot to resume and complete parked turn 2 after budget raise, hits=%d", hits.Load())
	}
}

func TestSec164S2_AuthzInputValidationRateLimitAndVisionModelResume(t *testing.T) {
	ctx := context.Background()
	srv, st, _, _, owner, alice, otherAdmin, m, hits := setupBudgetServer(t, nil)

	coOwner, _ := st.CreateUser(ctx, model.User{ID: "u-coowner", Username: "coowner", Role: model.UserRoleUser})
	viewer, _ := st.CreateUser(ctx, model.User{ID: "u-viewer", Username: "viewer", Role: model.UserRoleUser})
	disabledAdmin, _ := st.CreateUser(ctx, model.User{ID: "u-disadm", Username: "disadm", Role: model.UserRoleAdmin, Disabled: true})

	rec := doBudgetReq(t, srv, owner.ID, http.MethodPost, "/api/account/llm/models/"+m.ID+"/grants", map[string]any{
		"user_id": alice.ID, "token_limit": 1000, "budget_period": "day",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("owner POST grant = %d: %s", rec.Code, rec.Body.String())
	}

	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: alice.ID, CreatedBy: alice.ID, Slug: "alice-sec-pod", DisplayName: "Alice Sec Pod"})
	_ = st.SetPodMember(ctx, pod.ID, coOwner.ID, model.PodRoleOwner)
	_ = st.SetPodMember(ctx, pod.ID, viewer.ID, model.PodRoleViewer)

	for _, attacker := range []model.User{alice, coOwner, viewer, otherAdmin, disabledAdmin} {
		for _, tc := range []struct {
			method, path string
			body         any
		}{
			{http.MethodGet, "/api/account/llm/models/" + m.ID + "/grants", nil},
			{http.MethodPost, "/api/account/llm/models/" + m.ID + "/grants", map[string]any{"user_id": viewer.ID, "token_limit": 500, "budget_period": "day"}},
			{http.MethodPut, "/api/account/llm/models/" + m.ID + "/grants/" + alice.ID, map[string]any{"token_limit": 0, "budget_period": ""}},
			{http.MethodDelete, "/api/account/llm/models/" + m.ID + "/grants/" + alice.ID, nil},
		} {
			r := doBudgetReq(t, srv, attacker.ID, tc.method, tc.path, tc.body)
			if r.Code != http.StatusForbidden && r.Code != http.StatusNotFound && r.Code != http.StatusUnauthorized {
				t.Fatalf("attacker %s %s %s = %d (want 401/403/404): %s", attacker.Username, tc.method, tc.path, r.Code, r.Body.String())
			}
		}
	}

	rawBadPayloads := []string{
		`{"token_limit": 100.5, "budget_period": "day"}`,
		`{"token_limit": "1000", "budget_period": "day"}`,
		`{"token_limit": -1, "budget_period": "day"}`,
		`{"token_limit": 9223372036854775807, "budget_period": "day"}`,
		`{"token_limit": 1000000000000001, "budget_period": "month"}`,
		`{"token_limit": 1000, "budget_period": "day' OR '1'='1"}`,
		`{"token_limit": 1000, "budget_period": ""}`,
		`{"token_limit": 0, "budget_period": "week"}`,
	}
	for _, raw := range rawBadPayloads {
		req := httptest.NewRequest(http.MethodPut, "/api/account/llm/models/"+m.ID+"/grants/"+alice.ID, strings.NewReader(raw))
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(context.WithValue(req.Context(), testUserCtxKey{}, owner.ID))
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("bad raw payload %s = %d, want 400: %s", raw, rr.Code, rr.Body.String())
		}
	}

	now := time.Now().UTC()
	_ = st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{{
		SpenderUserID: alice.ID, EndpointOwnerUserID: owner.ID, LLMModelID: m.ID,
		BotID: "secret-bot-id", TaskID: "secret-task-id", Purpose: model.UsagePurposeTurn,
		PromptTokens: 400, CompletionTokens: 100, Day: now.Format("2006-01-02"), CreatedAt: now,
	}})
	for _, q := range []string{
		"?range=30d&grantee_user_id=%27%20OR%20%271%27%3D%271",
		"?range=30d&model_id=%27%20UNION%20SELECT%20*%20FROM%20users%20--",
		"?range=all&owner_user_id=" + owner.ID,
	} {
		rr := doBudgetReq(t, srv, otherAdmin.ID, http.MethodGet, "/api/account/llm/shared-usage"+q, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("otherAdmin shared-usage %s = %d", q, rr.Code)
		}
		var resp model.AccountSharedLLMUsageResponse
		_ = json.Unmarshal(rr.Body.Bytes(), &resp)
		if resp.Totals.Calls != 0 || len(resp.ByModel) != 0 {
			t.Fatalf("otherAdmin leaked rows via %s: %+v", q, resp)
		}
	}

	for i := 0; i < 30; i++ {
		rr := doBudgetReq(t, srv, owner.ID, http.MethodGet, "/api/account/llm/shared-usage?range=today", nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("owner req %d = %d, want 200", i+1, rr.Code)
		}
	}
	if rr := doBudgetReq(t, srv, owner.ID, http.MethodGet, "/api/account/llm/shared-usage?range=today", nil); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("owner 31st req = %d, want 429", rr.Code)
	}
	if rr := doBudgetReq(t, srv, otherAdmin.ID, http.MethodGet, "/api/account/llm/shared-usage?range=today", nil); rr.Code != http.StatusOK {
		t.Fatalf("otherAdmin blocked by owner's rate limit! code=%d", rr.Code)
	}

	// Verify F3 server hook: switching a vision-paused bot's VisionLLMModelID via
	// PUT /api/bots/{botID} immediately resumes the bot!
	eps, _ := st.ListLLMEndpointsByOwner(ctx, owner.ID)
	mUnlimited, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: eps[0].ID, OwnerUserID: owner.ID, ModelID: "vision-unlimited", DisplayName: "Vision Unlimited",
		MaxTokens: 256, SupportsTools: true, SupportsVision: true, Enabled: true,
	})
	_, _ = st.GrantLLMModel(ctx, alice.ID, owner.ID, mUnlimited.ID)
	bot, _ := st.CreateBot(ctx, model.Bot{
		PodID: pod.ID, Name: "vis-bot", DisplayName: "Vis Bot",
		LLMModelID: mUnlimited.ID, VisionLLMModelID: m.ID, State: model.BotStatePausedBudget,
	})
	_ = st.UpsertBotBudgetPause(ctx, model.BotBudgetPause{
		BotID: bot.ID, PodID: pod.ID, SpenderID: alice.ID, LLMModelID: m.ID, Purpose: "vision",
		BudgetPeriod: model.BudgetPeriodDay, TokenLimit: 1000, TokensUsed: 1100,
		ResetAt: now.Add(time.Hour), PausedAt: now,
	})
	_, _ = st.EnqueueMailbox(ctx, model.MailboxEvent{
		BotID: bot.ID, PodID: pod.ID, EventType: model.EventUserMessage,
		Payload: json.RawMessage(`{"content":"resumed vision","already_appended":true}`),
		Status:  model.MailboxPausedBudget, CreatedAt: now,
	})

	putRec := doBudgetReq(t, srv, alice.ID, http.MethodPut, "/api/bots/"+bot.ID, map[string]any{
		"name":                bot.Name,
		"display_name":        bot.DisplayName,
		"llm_model_id":        mUnlimited.ID,
		"vision_llm_model_id": mUnlimited.ID,
	})
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT update vision model = %d: %s", putRec.Code, putRec.Body.String())
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && hits.Load() == 0 {
		time.Sleep(15 * time.Millisecond)
	}
	if hits.Load() == 0 {
		t.Fatalf("switching VisionLLMModelID via PUT /api/bots/{id} failed to resume vision-paused bot")
	}

	srv.SetLLMUsageQueryTimeout(1 * time.Nanosecond)
	rr := doBudgetReq(t, srv, alice.ID, http.MethodGet, "/api/account/llm/shared-usage?range=all", nil)
	if rr.Code == http.StatusServiceUnavailable && (strings.Contains(rr.Body.String(), "SELECT") || strings.Contains(rr.Body.String(), "sqlite")) {
		t.Fatalf("503 response leaked internal details: %s", rr.Body.String())
	}
}
