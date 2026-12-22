package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestAccountLLMUsageAuthzPrivacyRedactionAndReadTimeResolution(t *testing.T) {
	ctx := context.Background()
	srv, st, _, _ := newStage3FidoLLMServer(t)

	// Enroll admin (grantor) and bob (grantee) with real FIDO sessions.
	adminKey := newFidoKey(t)
	adminID, adminCookies := bootstrapAdmin(t, srv, st, "admin", adminKey)
	tok := mintToken(t, st, "invite", "bob", model.UserRoleUser)
	code, beginBody := registrationBegin(t, srv, tok, "bob")
	if code != http.StatusOK {
		t.Fatalf("bob registrationBegin: %d", code)
	}
	code, _, bobCookies := registrationFinish(t, srv, tok, beginBody, newFidoKey(t))
	if code != http.StatusOK {
		t.Fatalf("bob registrationFinish: %d", code)
	}
	bobUser, err := st.GetUserByUsername(ctx, "bob")
	if err != nil {
		t.Fatalf("GetUserByUsername bob: %v", err)
	}

	// Admin creates an endpoint with a sensitive URL/name and two models.
	ep, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		ID:          "ep-secret",
		OwnerUserID: adminID,
		Name:        "SecretInternalGPUBox",
		BaseURL:     "http://10.99.88.77:8080/v1",
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateLLMEndpoint: %v", err)
	}
	sharedModel, err := st.CreateLLMModel(ctx, model.LLMModel{
		ID:          "m-shared",
		EndpointID:  ep.ID,
		OwnerUserID: adminID,
		ModelID:     "qwen-35b",
		DisplayName: "Shared Qwen",
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateLLMModel shared: %v", err)
	}
	revokedModel, err := st.CreateLLMModel(ctx, model.LLMModel{
		ID:          "m-revoked",
		EndpointID:  ep.ID,
		OwnerUserID: adminID,
		ModelID:     "secret-internal-model",
		DisplayName: "Secret Internal Model Name",
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateLLMModel revoked: %v", err)
	}
	if _, err := st.GrantLLMModel(ctx, bobUser.ID, adminID, sharedModel.ID); err != nil {
		t.Fatalf("GrantLLMModel: %v", err)
	}
	if _, err := st.GrantLLMModel(ctx, bobUser.ID, adminID, revokedModel.ID); err != nil {
		t.Fatalf("GrantLLMModel revoked: %v", err)
	}
	if err := st.RevokeLLMModelGrant(ctx, adminID, revokedModel.ID, bobUser.ID); err != nil {
		t.Fatalf("RevokeLLMModelGrant: %v", err)
	}

	// Bob owns: one normal Pod+bot, one LOCKED encrypted Pod+bot, and one deleted bot ID.
	plainPod, err := st.CreatePod(ctx, model.Pod{ID: "pod-plain", OwnerUserID: bobUser.ID, CreatedBy: bobUser.ID, Slug: "dev-pod", DisplayName: "Dev Pod"})
	if err != nil {
		t.Fatalf("CreatePod plain: %v", err)
	}
	plainBot, err := st.CreateBot(ctx, model.Bot{ID: "bot-plain", PodID: plainPod.ID, Name: "coder", DisplayName: "Coder Bot"})
	if err != nil {
		t.Fatalf("CreateBot plain: %v", err)
	}
	encPod, err := st.CreatePod(ctx, model.Pod{ID: "pod-enc", OwnerUserID: bobUser.ID, CreatedBy: bobUser.ID, Slug: "topsecret-vault", DisplayName: "TopSecret Vault", Encrypted: true})
	if err != nil {
		t.Fatalf("CreatePod enc: %v", err)
	}
	encBot, err := st.CreateBot(ctx, model.Bot{ID: "bot-enc", PodID: encPod.ID, Name: "secret-agent", DisplayName: "Secret Agent"})
	if err != nil {
		t.Fatalf("CreateBot enc: %v", err)
	}
	adminPod, err := st.CreatePod(ctx, model.Pod{ID: "pod-admin", OwnerUserID: adminID, CreatedBy: adminID, Slug: "admin-ops"})
	if err != nil {
		t.Fatalf("CreatePod admin: %v", err)
	}
	adminBot, err := st.CreateBot(ctx, model.Bot{ID: "bot-admin", PodID: adminPod.ID, Name: "ops-bot"})
	if err != nil {
		t.Fatalf("CreateBot admin: %v", err)
	}

	now := time.Now().UTC()
	cached300 := int64(300)
	if err := st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{
		{
			SpenderUserID: bobUser.ID, EndpointOwnerUserID: adminID, EndpointID: ep.ID,
			LLMModelID: sharedModel.ID, BotID: plainBot.ID, Purpose: model.UsagePurposeTurn,
			PromptTokens: 1000, CompletionTokens: 200, CachedPromptTokens: &cached300,
			DurationMS: 900, CreatedAt: now,
		},
		{
			SpenderUserID: bobUser.ID, EndpointOwnerUserID: adminID, EndpointID: ep.ID,
			LLMModelID: revokedModel.ID, BotID: encBot.ID, Purpose: model.UsagePurposeCompaction,
			PromptTokens: 500, CompletionTokens: 100, Estimated: true,
			DurationMS: 400, CreatedAt: now,
		},
		{
			SpenderUserID: bobUser.ID, EndpointOwnerUserID: adminID, EndpointID: ep.ID,
			LLMModelID: "m-deleted-uuid", BotID: "bot-deleted-uuid", Purpose: model.UsagePurposeTaskTitle,
			PromptTokens: 150, CompletionTokens: 25,
			DurationMS: 100, CreatedAt: now,
		},
		// Admin's own spend — must never appear in bob's response, and bob's spend must never appear in admin's response!
		{
			SpenderUserID: adminID, EndpointOwnerUserID: adminID, EndpointID: ep.ID,
			LLMModelID: sharedModel.ID, BotID: adminBot.ID, Purpose: model.UsagePurposeTurn,
			PromptTokens: 9999, CompletionTokens: 1111,
			DurationMS: 5000, CreatedAt: now,
		},
	}); err != nil {
		t.Fatalf("InsertLLMUsageBatch: %v", err)
	}

	// 1. Unauthenticated request is rejected with 401.
	reqUnauth := httptest.NewRequest(http.MethodGet, "/api/account/llm/usage", nil)
	recUnauth := httptest.NewRecorder()
	srv.ServeHTTP(recUnauth, reqUnauth)
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", recUnauth.Code)
	}

	// 2. Invalid range returns 400.
	reqBad := httptest.NewRequest(http.MethodGet, "/api/account/llm/usage?range=bogus", nil)
	for _, c := range bobCookies {
		reqBad.AddCookie(c)
	}
	recBad := httptest.NewRecorder()
	srv.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("invalid range status = %d, want 400", recBad.Code)
	}

	// 3. Bob queries his own usage (even attempting ?user_id=admin must be ignored!).
	reqBob := httptest.NewRequest(http.MethodGet, "/api/account/llm/usage?range=30d&user_id="+adminID, nil)
	for _, c := range bobCookies {
		reqBob.AddCookie(c)
	}
	recBob := httptest.NewRecorder()
	srv.ServeHTTP(recBob, reqBob)
	if recBob.Code != http.StatusOK {
		t.Fatalf("bob usage status = %d body=%s", recBob.Code, recBob.Body.String())
	}
	if cc := recBob.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("expected Cache-Control: no-store, got %q", cc)
	}
	rawBobBody := recBob.Body.String()

	// Privacy assertions on Bob's JSON:
	// - Must NEVER leak grantor's endpoint name, base URL, revoked model name, admin's bot/pod name, or locked encrypted Pod/bot name!
	for _, forbidden := range []string{
		"SecretInternalGPUBox",
		"10.99.88.77",
		"Secret Internal Model Name",
		"secret-internal-model",
		"admin-ops",
		"ops-bot",
		"topsecret-vault",
		"TopSecret Vault",
		"secret-agent",
		"Secret Agent",
	} {
		if strings.Contains(rawBobBody, forbidden) {
			t.Fatalf("bob usage leaked forbidden string %q: %s", forbidden, rawBobBody)
		}
	}

	var bobResp model.AccountLLMUsageResponse
	if err := json.Unmarshal(recBob.Body.Bytes(), &bobResp); err != nil {
		t.Fatalf("decode bob usage: %v", err)
	}
	if bobResp.Totals.Calls != 3 || bobResp.Totals.TotalTokens != 1975 || bobResp.Totals.EstimatedCalls != 1 {
		t.Fatalf("unexpected bob totals: %+v", bobResp.Totals)
	}
	if bobResp.Totals.CachedPromptTokens == nil || *bobResp.Totals.CachedPromptTokens != 300 {
		t.Fatalf("unexpected bob cached tokens: %v", bobResp.Totals.CachedPromptTokens)
	}

	// Verify model resolution: sharedModel -> "Shared Qwen" (@admin);
	// revokedModel (still exists, share revoked) -> "unavailable model" (no name leak);
	// deleted model -> "deleted model".
	modelByID := map[string]model.AccountLLMUsageModelView{}
	for _, m := range bobResp.ByModel {
		modelByID[m.LLMModelID] = m
	}
	if sm := modelByID[sharedModel.ID]; sm.ModelLabel != "Shared Qwen" || !sm.Shared || sm.SharedBy != "@admin" || sm.Deleted || sm.Unavailable {
		t.Fatalf("unexpected sharedModel view: %+v", sm)
	}
	if rm := modelByID[revokedModel.ID]; rm.ModelLabel != "unavailable model" || !rm.Unavailable || rm.Deleted || rm.Shared || rm.ModelWireID != "" || rm.SharedBy != "" {
		t.Fatalf("revoked model should resolve as unavailable model (no name/shared leak), got %+v", rm)
	}
	if dm := modelByID["m-deleted-uuid"]; dm.ModelLabel != "deleted model" || !dm.Deleted || dm.Unavailable {
		t.Fatalf("deleted model view mismatch: %+v", dm)
	}

	// Verify bot resolution: plainBot -> "Coder Bot", locked encBot -> encrypted_locked, deleted -> "deleted bot".
	botByID := map[string]model.AccountLLMUsageBotView{}
	for _, b := range bobResp.ByBot {
		botByID[b.BotID] = b
	}
	if pb := botByID[plainBot.ID]; pb.BotName != "Coder Bot" || pb.PodSlug != "dev-pod" || pb.Deleted || pb.EncryptedLocked {
		t.Fatalf("unexpected plainBot view: %+v", pb)
	}
	if eb := botByID[encBot.ID]; !eb.EncryptedLocked || eb.PodSlug != "" || eb.PodName != "" {
		t.Fatalf("locked encrypted bot must be redacted: %+v", eb)
	}
	if db := botByID["bot-deleted-uuid"]; db.BotName != "deleted bot" || !db.Deleted {
		t.Fatalf("deleted bot view mismatch: %+v", db)
	}

	// 4. Admin queries own usage (even attempting ?user_id=bob must return ONLY admin's own spend, zero bob bot/Pod names!).
	reqAdm := httptest.NewRequest(http.MethodGet, "/api/account/llm/usage?range=30d&user_id="+bobUser.ID, nil)
	for _, c := range adminCookies {
		reqAdm.AddCookie(c)
	}
	recAdm := httptest.NewRecorder()
	srv.ServeHTTP(recAdm, reqAdm)
	if recAdm.Code != http.StatusOK {
		t.Fatalf("admin usage status = %d body=%s", recAdm.Code, recAdm.Body.String())
	}
	rawAdmBody := recAdm.Body.String()
	for _, forbidden := range []string{"dev-pod", "Dev Pod", "Coder Bot", "topsecret-vault", "Secret Agent", bobUser.ID} {
		if strings.Contains(rawAdmBody, forbidden) {
			t.Fatalf("admin own-usage leaked bob data %q: %s", forbidden, rawAdmBody)
		}
	}
	var admResp model.AccountLLMUsageResponse
	if err := json.Unmarshal(recAdm.Body.Bytes(), &admResp); err != nil {
		t.Fatalf("decode admin usage: %v", err)
	}
	if admResp.Totals.Calls != 1 || admResp.Totals.TotalTokens != 11110 {
		t.Fatalf("unexpected admin totals: %+v", admResp.Totals)
	}

	// 5. Existing delete-confirmation reference endpoint GET /api/account/llm/models/{id}/usage still works untouched!
	reqRef := httptest.NewRequest(http.MethodGet, "/api/account/llm/models/"+sharedModel.ID+"/usage", nil)
	for _, c := range adminCookies {
		reqRef.AddCookie(c)
	}
	recRef := httptest.NewRecorder()
	srv.ServeHTTP(recRef, reqRef)
	if recRef.Code != http.StatusOK || !strings.Contains(recRef.Body.String(), `"grants"`) || !strings.Contains(recRef.Body.String(), `"bots"`) {
		t.Fatalf("existing delete-ref route broken: status=%d body=%s", recRef.Code, recRef.Body.String())
	}
}
