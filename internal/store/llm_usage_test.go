package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func int64Ptr(v int64) *int64 { return &v }

func TestLLMUsageSurvivesRevocationDeletionsAndResetPodHistory(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	admin, err := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})
	if err != nil {
		t.Fatalf("CreateUser admin: %v", err)
	}
	bob, err := st.CreateUser(ctx, model.User{ID: "u-bob", Username: "bob", Role: model.UserRoleUser})
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}
	ep, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		ID: "ep-1", OwnerUserID: admin.ID, Name: "Local", BaseURL: "http://127.0.0.1:8080/v1", Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateLLMEndpoint: %v", err)
	}
	m, err := st.CreateLLMModel(ctx, model.LLMModel{
		ID: "m-1", EndpointID: ep.ID, OwnerUserID: admin.ID, ModelID: "qwen", DisplayName: "Qwen", Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateLLMModel: %v", err)
	}
	if _, err := st.GrantLLMModel(ctx, bob.ID, admin.ID, m.ID); err != nil {
		t.Fatalf("GrantLLMModel: %v", err)
	}

	pod, err := st.CreatePod(ctx, model.Pod{ID: "pod-bob", OwnerUserID: bob.ID, CreatedBy: bob.ID, Slug: "work"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{ID: "bot-bob", PodID: pod.ID, Name: "coder"})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	err = st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{
		{
			SpenderUserID:       bob.ID,
			EndpointOwnerUserID: admin.ID,
			EndpointID:          ep.ID,
			LLMModelID:          m.ID,
			BotID:               bot.ID,
			Purpose:             model.UsagePurposeTurn,
			Priority:            model.PriorityUI,
			PromptTokens:        1000,
			CompletionTokens:    250,
			CachedPromptTokens:  int64Ptr(600),
			Estimated:           false,
			DurationMS:          1200,
			CreatedAt:           now,
		},
		{
			SpenderUserID:       bob.ID,
			EndpointOwnerUserID: admin.ID,
			EndpointID:          ep.ID,
			LLMModelID:          m.ID,
			BotID:               bot.ID,
			TaskID:              "task-1",
			Purpose:             model.UsagePurposeTaskTitle,
			Priority:            model.PriorityCompaction,
			PromptTokens:        200,
			CompletionTokens:    30,
			CachedPromptTokens:  nil, // unknown / absent
			Estimated:           true,
			DurationMS:          150,
			CreatedAt:           now.Add(time.Minute),
		},
		// Admin's own usage must not bleed into bob's query.
		{
			SpenderUserID:       admin.ID,
			EndpointOwnerUserID: admin.ID,
			EndpointID:          ep.ID,
			LLMModelID:          m.ID,
			BotID:               "bot-admin",
			Purpose:             model.UsagePurposeTurn,
			PromptTokens:        5000,
			CompletionTokens:    500,
			CreatedAt:           now,
		},
	})
	if err != nil {
		t.Fatalf("InsertLLMUsageBatch: %v", err)
	}

	// Revoke grant, re-grant, revoke again, reset Pod history, delete bot,
	// delete Pod, delete model, delete endpoint: ledger history MUST survive.
	if err := st.RevokeLLMModelGrant(ctx, admin.ID, m.ID, bob.ID); err != nil {
		t.Fatalf("RevokeLLMModelGrant: %v", err)
	}
	if _, err := st.GrantLLMModel(ctx, bob.ID, admin.ID, m.ID); err != nil {
		t.Fatalf("re-grant: %v", err)
	}
	if err := st.RevokeLLMModelGrant(ctx, admin.ID, m.ID, bob.ID); err != nil {
		t.Fatalf("second revoke: %v", err)
	}
	if err := st.ResetPodHistory(ctx, pod.ID); err != nil {
		t.Fatalf("ResetPodHistory: %v", err)
	}
	if err := st.DeleteBot(ctx, bot.ID); err != nil {
		t.Fatalf("DeleteBot: %v", err)
	}
	if err := st.DeletePod(ctx, pod.ID); err != nil {
		t.Fatalf("DeletePod: %v", err)
	}
	if err := st.DeleteLLMModel(ctx, admin.ID, m.ID, false); err != nil {
		t.Fatalf("DeleteLLMModel: %v", err)
	}
	if err := st.DeleteLLMEndpoint(ctx, admin.ID, ep.ID, false); err != nil {
		t.Fatalf("DeleteLLMEndpoint: %v", err)
	}

	rep, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: bob.ID})
	if err != nil {
		t.Fatalf("QueryUserLLMUsage: %v", err)
	}
	if rep.Totals.Calls != 2 || rep.Totals.EstimatedCalls != 1 {
		t.Fatalf("unexpected call counts: %+v", rep.Totals)
	}
	// Total tokens = (1000+250) + (200+30) = 1480; cached (600) is NOT double-counted.
	if rep.Totals.PromptTokens != 1200 || rep.Totals.CompletionTokens != 280 || rep.Totals.TotalTokens != 1480 {
		t.Fatalf("unexpected token totals: %+v", rep.Totals)
	}
	if rep.Totals.CachedPromptTokens == nil || *rep.Totals.CachedPromptTokens != 600 || rep.Totals.CachedReportedCalls != 1 {
		t.Fatalf("unexpected cached totals: %+v", rep.Totals)
	}
	if rep.Totals.DurationMS != 1350 {
		t.Fatalf("unexpected duration: %d", rep.Totals.DurationMS)
	}
	if len(rep.ByModel) != 1 || rep.ByModel[0].LLMModelID != m.ID || rep.ByModel[0].EndpointOwnerUserID != admin.ID {
		t.Fatalf("unexpected ByModel: %+v", rep.ByModel)
	}
	if len(rep.ByBot) != 1 || rep.ByBot[0].BotID != bot.ID {
		t.Fatalf("unexpected ByBot: %+v", rep.ByBot)
	}
	if len(rep.ByPurpose) != 2 {
		t.Fatalf("unexpected ByPurpose: %+v", rep.ByPurpose)
	}
	// TaskTitle row had absent cached tokens -> must stay nil (unknown, not 0).
	for _, p := range rep.ByPurpose {
		if p.Purpose == model.UsagePurposeTaskTitle && p.CachedPromptTokens != nil {
			t.Fatalf("expected nil CachedPromptTokens for task_title, got %d", *p.CachedPromptTokens)
		}
		if p.Purpose == model.UsagePurposeTurn && (p.CachedPromptTokens == nil || *p.CachedPromptTokens != 600) {
			t.Fatalf("expected CachedPromptTokens=600 for turn, got %v", p.CachedPromptTokens)
		}
	}
}

func TestLLMUsageCachedZeroVsUnknown(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "cached.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	if err := st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{
		{
			SpenderUserID: "u1", EndpointOwnerUserID: "u1", EndpointID: "e1", LLMModelID: "m-zero",
			BotID: "b1", Purpose: model.UsagePurposeTurn, PromptTokens: 100, CompletionTokens: 10,
			CachedPromptTokens: int64Ptr(0), CreatedAt: now,
		},
		{
			SpenderUserID: "u1", EndpointOwnerUserID: "u1", EndpointID: "e1", LLMModelID: "m-unknown",
			BotID: "b1", Purpose: model.UsagePurposeTurn, PromptTokens: 100, CompletionTokens: 10,
			CachedPromptTokens: nil, CreatedAt: now,
		},
	}); err != nil {
		t.Fatalf("InsertLLMUsageBatch: %v", err)
	}

	rep, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: "u1"})
	if err != nil {
		t.Fatalf("QueryUserLLMUsage: %v", err)
	}
	byM := map[string]model.LLMUsageModelRow{}
	for _, r := range rep.ByModel {
		byM[r.LLMModelID] = r
	}
	if byM["m-zero"].CachedPromptTokens == nil || *byM["m-zero"].CachedPromptTokens != 0 {
		t.Fatalf("m-zero should report explicit 0 cached tokens, got %v", byM["m-zero"].CachedPromptTokens)
	}
	if byM["m-unknown"].CachedPromptTokens != nil {
		t.Fatalf("m-unknown should report nil (unknown), got %d", *byM["m-unknown"].CachedPromptTokens)
	}
}

func TestLLMUsageRollupIdempotencyAndMidRollupCrashSafety(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "rollup.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 22, 15, 0, 0, 0, time.UTC)
	day35 := now.AddDate(0, 0, -35) // eligible (< cutoff 2026-11-22)
	day31 := now.AddDate(0, 0, -31) // eligible
	day30 := now.AddDate(0, 0, -30) // exact cutoff (kept raw!)
	day0 := now                     // today (kept raw!)

	// 5 rows on day35 (forces 3 batches when batchSize=2), 3 rows on day31,
	// 1 row on day30, 1 row today.
	var batch []model.LLMUsageEvent
	for i := 0; i < 5; i++ {
		batch = append(batch, model.LLMUsageEvent{
			SpenderUserID: "u-bob", EndpointOwnerUserID: "u-admin", EndpointID: "ep-1", LLMModelID: "m-1",
			BotID: "bot-1", Purpose: model.UsagePurposeTurn,
			PromptTokens: 100, CompletionTokens: 20, CachedPromptTokens: int64Ptr(50),
			DurationMS: 100, CreatedAt: day35.Add(time.Duration(i) * time.Minute),
		})
	}
	for i := 0; i < 3; i++ {
		batch = append(batch, model.LLMUsageEvent{
			SpenderUserID: "u-bob", EndpointOwnerUserID: "u-admin", EndpointID: "ep-1", LLMModelID: "m-1",
			BotID: "bot-1", Purpose: model.UsagePurposeCompaction,
			PromptTokens: 300, CompletionTokens: 40, CachedPromptTokens: nil, Estimated: true,
			DurationMS: 200, CreatedAt: day31.Add(time.Duration(i) * time.Minute),
		})
	}
	batch = append(batch,
		model.LLMUsageEvent{
			SpenderUserID: "u-bob", EndpointOwnerUserID: "u-admin", EndpointID: "ep-1", LLMModelID: "m-1",
			BotID: "bot-1", Purpose: model.UsagePurposeTurn,
			PromptTokens: 50, CompletionTokens: 10, DurationMS: 50, CreatedAt: day30,
		},
		model.LLMUsageEvent{
			SpenderUserID: "u-bob", EndpointOwnerUserID: "u-admin", EndpointID: "ep-1", LLMModelID: "m-1",
			BotID: "bot-2", Purpose: model.UsagePurposeVision,
			PromptTokens: 800, CompletionTokens: 50, CachedPromptTokens: int64Ptr(0),
			DurationMS: 400, CreatedAt: day0,
		},
	)
	if err := st.InsertLLMUsageBatch(ctx, batch); err != nil {
		t.Fatalf("InsertLLMUsageBatch: %v", err)
	}

	// Snapshot expected totals BEFORE any rollup.
	before, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: "u-bob"})
	if err != nil {
		t.Fatalf("QueryUserLLMUsage before: %v", err)
	}

	// Simulate a crash mid-rollup: batchSize=2, commit batch 0 (first 2 rows of
	// day35), then abort/rollback right before committing batch 1!
	crashErr := errors.New("simulated crash before commit")
	partialRes, err := st.rollupLLMUsageWithHook(ctx, now, 2, func(day string, batchIdx int) error {
		if batchIdx == 1 {
			return crashErr
		}
		return nil
	})
	if !errors.Is(err, crashErr) {
		t.Fatalf("expected simulated crash error, got %v", err)
	}
	if partialRes.RawRowsRolled != 2 {
		t.Fatalf("expected 2 rows rolled before simulated crash, got %d", partialRes.RawRowsRolled)
	}

	// Even in the half-rolled crashed state, combined query totals MUST match
	// before exactly (zero loss, zero double-count)!
	mid, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: "u-bob"})
	if err != nil {
		t.Fatalf("QueryUserLLMUsage mid-crash: %v", err)
	}
	if mid.Totals.Calls != before.Totals.Calls ||
		mid.Totals.PromptTokens != before.Totals.PromptTokens ||
		mid.Totals.CompletionTokens != before.Totals.CompletionTokens ||
		mid.Totals.EstimatedCalls != before.Totals.EstimatedCalls ||
		mid.Totals.DurationMS != before.Totals.DurationMS ||
		*mid.Totals.CachedPromptTokens != *before.Totals.CachedPromptTokens {
		t.Fatalf("mid-crash totals diverged!\nbefore=%+v\nmid   =%+v", before.Totals, mid.Totals)
	}

	// Now resume with normal RollupLLMUsage: finishes remaining 3 rows of day35
	// + 3 rows of day31 = 6 rows.
	res2, err := st.RollupLLMUsage(ctx, now)
	if err != nil {
		t.Fatalf("RollupLLMUsage recovery: %v", err)
	}
	if res2.RawRowsRolled != 6 {
		t.Fatalf("expected 6 remaining rows rolled, got %+v", res2)
	}

	// Running RollupLLMUsage again must be strictly idempotent (0 rows rolled).
	res3, err := st.RollupLLMUsage(ctx, now)
	if err != nil {
		t.Fatalf("RollupLLMUsage idempotent second run: %v", err)
	}
	if res3.RawRowsRolled != 0 || res3.DaysProcessed != 0 {
		t.Fatalf("expected 0 rows on second run, got %+v", res3)
	}

	// Verify only day30 and day0 remain in raw llm_usage_events (2 rows).
	var rawLeft int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM llm_usage_events`).Scan(&rawLeft); err != nil {
		t.Fatalf("count raw: %v", err)
	}
	if rawLeft != 2 {
		t.Fatalf("expected 2 raw rows kept (>=30d boundary), got %d", rawLeft)
	}

	// Verify post-rollup totals match pre-rollup totals identically.
	after, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: "u-bob"})
	if err != nil {
		t.Fatalf("QueryUserLLMUsage after: %v", err)
	}
	if after.Totals.Calls != before.Totals.Calls ||
		after.Totals.PromptTokens != before.Totals.PromptTokens ||
		after.Totals.CompletionTokens != before.Totals.CompletionTokens ||
		after.Totals.EstimatedCalls != before.Totals.EstimatedCalls ||
		after.Totals.DurationMS != before.Totals.DurationMS ||
		after.Totals.CachedReportedCalls != before.Totals.CachedReportedCalls ||
		*after.Totals.CachedPromptTokens != *before.Totals.CachedPromptTokens {
		t.Fatalf("post-rollup totals diverged!\nbefore=%+v\nafter =%+v", before.Totals, after.Totals)
	}

	// Verify Stage 2 owner-of-grantees query shape (per grantee split by purpose,
	// zero bot/Pod columns) uses the owner index cleanly across raw + daily.
	var ownerGranteeTotal int64
	if err := st.db.QueryRowContext(ctx, `
		SELECT SUM(prompt_tokens + completion_tokens) FROM (
			SELECT prompt_tokens, completion_tokens FROM llm_usage_daily
			 WHERE endpoint_owner_user_id = 'u-admin' AND spender_user_id = 'u-bob'
			UNION ALL
			SELECT prompt_tokens, completion_tokens FROM llm_usage_events
			 WHERE endpoint_owner_user_id = 'u-admin' AND spender_user_id = 'u-bob'
		)`).Scan(&ownerGranteeTotal); err != nil {
		t.Fatalf("stage 2 owner query check: %v", err)
	}
	if ownerGranteeTotal != before.Totals.TotalTokens {
		t.Fatalf("stage 2 owner total=%d, want %d", ownerGranteeTotal, before.Totals.TotalTokens)
	}
}
