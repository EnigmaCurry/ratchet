package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// Disabled shared model/endpoint redaction (matching /api/account/llm while
// owner's own disabled model keeps its name), IDOR query parameter matrix, and
// per-user 30/min rate limit on GET /api/account/llm/usage.
func TestLedgerSec_DisabledSharedModelLeakIDORAndRateLimit(t *testing.T) {
	ctx := context.Background()
	srv, st, _, _ := newStage3FidoLLMServer(t)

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
		t.Fatal(err)
	}

	epDisabled, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		ID:          "ep-disabled-shared",
		OwnerUserID: adminID,
		Name:        "AdminHiddenEndpoint",
		BaseURL:     "http://10.11.12.13:8080/v1",
		Enabled:     false,
	})
	if err != nil {
		t.Fatal(err)
	}
	mDisabledEp, err := st.CreateLLMModel(ctx, model.LLMModel{
		ID:          "m-disabled-ep",
		EndpointID:  epDisabled.ID,
		OwnerUserID: adminID,
		ModelID:     "secret-disabled-ep-wire",
		DisplayName: "Secret Disabled EP Model",
		Enabled:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	epEnabled, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		ID:          "ep-enabled",
		OwnerUserID: adminID,
		Name:        "AdminEnabledEP",
		BaseURL:     "http://10.11.12.14:8080/v1",
		Enabled:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	mDisabledModel, err := st.CreateLLMModel(ctx, model.LLMModel{
		ID:          "m-disabled-model",
		EndpointID:  epEnabled.ID,
		OwnerUserID: adminID,
		ModelID:     "secret-disabled-model-wire",
		DisplayName: "Secret Disabled Model",
		Enabled:     false,
	})
	if err != nil {
		t.Fatal(err)
	}
	mAdminPrivate, err := st.CreateLLMModel(ctx, model.LLMModel{
		ID:          "m-admin-private",
		EndpointID:  epEnabled.ID,
		OwnerUserID: adminID,
		ModelID:     "admin-private-wire",
		DisplayName: "Admin Private Only",
		Enabled:     true,
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := st.GrantLLMModel(ctx, bobUser.ID, adminID, mDisabledEp.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GrantLLMModel(ctx, bobUser.ID, adminID, mDisabledModel.ID); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	if err := st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{
		{SpenderUserID: bobUser.ID, EndpointOwnerUserID: adminID, EndpointID: epDisabled.ID, LLMModelID: mDisabledEp.ID, Purpose: model.UsagePurposeTurn, PromptTokens: 100, CompletionTokens: 20, CreatedAt: now},
		{SpenderUserID: bobUser.ID, EndpointOwnerUserID: adminID, EndpointID: epEnabled.ID, LLMModelID: mDisabledModel.ID, Purpose: model.UsagePurposeTurn, PromptTokens: 100, CompletionTokens: 20, CreatedAt: now},
		{SpenderUserID: adminID, EndpointOwnerUserID: adminID, EndpointID: epEnabled.ID, LLMModelID: mDisabledModel.ID, Purpose: model.UsagePurposeTurn, PromptTokens: 200, CompletionTokens: 50, CreatedAt: now},
		{SpenderUserID: adminID, EndpointOwnerUserID: adminID, EndpointID: epEnabled.ID, LLMModelID: mAdminPrivate.ID, Purpose: model.UsagePurposeTurn, PromptTokens: 5000, CompletionTokens: 500, CreatedAt: now},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Both /api/account/llm and /api/account/llm/usage hide disabled granted models/endpoints from Bob.
	reqLLM := httptest.NewRequest(http.MethodGet, "/api/account/llm", nil)
	for _, c := range bobCookies {
		reqLLM.AddCookie(c)
	}
	recLLM := httptest.NewRecorder()
	srv.ServeHTTP(recLLM, reqLLM)
	if strings.Contains(recLLM.Body.String(), "Secret Disabled Model") || strings.Contains(recLLM.Body.String(), "Secret Disabled EP Model") {
		t.Fatalf("/api/account/llm unexpectedly showed disabled granted models: %s", recLLM.Body.String())
	}

	reqUsage := httptest.NewRequest(http.MethodGet, "/api/account/llm/usage?range=30d", nil)
	for _, c := range bobCookies {
		reqUsage.AddCookie(c)
	}
	recUsage := httptest.NewRecorder()
	srv.ServeHTTP(recUsage, reqUsage)
	if recUsage.Code != http.StatusOK {
		t.Fatalf("bob usage status=%d body=%s", recUsage.Code, recUsage.Body.String())
	}
	body := recUsage.Body.String()
	for _, forbidden := range []string{
		"Secret Disabled Model",
		"secret-disabled-model-wire",
		"Secret Disabled EP Model",
		"secret-disabled-ep-wire",
		"@admin",
	} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("disabled granted model leaked %q in /api/account/llm/usage: %s", forbidden, body)
		}
	}
	var bobResp model.AccountLLMUsageResponse
	if err := json.Unmarshal(recUsage.Body.Bytes(), &bobResp); err != nil {
		t.Fatal(err)
	}
	if len(bobResp.ByModel) != 2 {
		t.Fatalf("expected 2 model rows for bob, got %+v", bobResp.ByModel)
	}
	for _, m := range bobResp.ByModel {
		if m.ModelLabel != "unavailable model" || !m.Unavailable || m.Deleted || m.Shared || m.ModelWireID != "" || m.SharedBy != "" {
			t.Fatalf("disabled shared model should render unavailable without shared/name metadata: %+v", m)
		}
	}

	// 2. IDOR matrix: bob tries every query parameter to read admin's spend or private model.
	for _, q := range []string{
		"?user_id=" + adminID,
		"?spender_user_id=" + adminID,
		"?owner_user_id=" + adminID,
		"?account_id=" + adminID,
		"?model_id=" + mAdminPrivate.ID,
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/account/llm/usage"+q, nil)
		for _, c := range bobCookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("query %s status %d", q, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "Admin Private Only") || strings.Contains(rec.Body.String(), "admin-private-wire") || strings.Contains(rec.Body.String(), "5500") {
			t.Fatalf("IDOR LEAK on %s: %s", q, rec.Body.String())
		}
	}

	// 3. Admin's own disabled model keeps its name, and Admin gets NO extra view of Bob in Stage 1.
	reqAdm := httptest.NewRequest(http.MethodGet, "/api/account/llm/usage?range=all&spender_user_id="+bobUser.ID+"&all_users=true", nil)
	for _, c := range adminCookies {
		reqAdm.AddCookie(c)
	}
	recAdm := httptest.NewRecorder()
	srv.ServeHTTP(recAdm, reqAdm)
	if recAdm.Code != http.StatusOK {
		t.Fatalf("admin usage status=%d body=%s", recAdm.Code, recAdm.Body.String())
	}
	var admResp model.AccountLLMUsageResponse
	if err := json.Unmarshal(recAdm.Body.Bytes(), &admResp); err != nil {
		t.Fatal(err)
	}
	if admResp.Totals.Calls != 2 || admResp.Totals.TotalTokens != 5750 {
		t.Fatalf("admin got unexpected rows in stage 1: %+v", admResp.Totals)
	}
	foundOwnDisabled := false
	for _, m := range admResp.ByModel {
		if m.LLMModelID == mDisabledModel.ID {
			foundOwnDisabled = true
			if m.ModelLabel != "Secret Disabled Model" || m.Unavailable || m.Deleted {
				t.Fatalf("owner's own disabled model should keep its name: %+v", m)
			}
		}
	}
	if !foundOwnDisabled {
		t.Fatalf("admin's own disabled model missing from admin usage: %+v", admResp.ByModel)
	}

	// 4. Per-user rate limit (30/min): Bob already made 6 requests above; firing
	//    35 more must hit 429, while Admin's separate per-user bucket stays 200.
	got429 := 0
	for i := 0; i < 35; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/account/llm/usage?range=all", nil)
		for _, c := range bobCookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code == http.StatusTooManyRequests {
			got429++
		}
	}
	if got429 == 0 {
		t.Fatalf("expected per-user rate limit (429) on rapid usage queries, got 0")
	}
	reqAdm2 := httptest.NewRequest(http.MethodGet, "/api/account/llm/usage?range=all", nil)
	for _, c := range adminCookies {
		reqAdm2.AddCookie(c)
	}
	recAdm2 := httptest.NewRecorder()
	srv.ServeHTTP(recAdm2, reqAdm2)
	if recAdm2.Code != http.StatusOK {
		t.Fatalf("bob's rate limit must not throttle admin: status=%d", recAdm2.Code)
	}
}

type blockingUsageStore struct {
	model.Store
}

func (b *blockingUsageStore) QueryUserLLMUsage(ctx context.Context, q model.LLMUsageQuery) (model.LLMUsageStoreReport, error) {
	<-ctx.Done()
	return model.LLMUsageStoreReport{}, ctx.Err()
}

func TestAccountLLMUsageQueryTimeoutReturns503(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "usage-timeout.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	u, err := st.CreateUser(ctx, model.User{ID: "u-to", Username: "timeoutuser", Role: model.UserRoleUser})
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Deps{
		Cfg:   config.Config{AuthMode: "dev"},
		Store: &blockingUsageStore{Store: st},
		UserFromContext: func(context.Context) string {
			return u.ID
		},
	})
	srv.SetLLMUsageQueryTimeout(25 * time.Millisecond)

	req := httptest.NewRequest(http.MethodGet, "/api/account/llm/usage?range=all", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on usage query timeout, got %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(strings.ToLower(rec.Body.String()), "timed out") {
		t.Fatalf("expected plain timeout message in 503 body, got %s", rec.Body.String())
	}
}
