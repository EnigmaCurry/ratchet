package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func openBudgetTestStore(t *testing.T) *SQLiteStore {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "budget.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestGrantBudgetUpdateRevokeRegrantAndPeriodSpend(t *testing.T) {
	st := openBudgetTestStore(t)
	ctx := context.Background()

	owner, err := st.CreateUser(ctx, model.User{Username: "owner", Role: model.UserRoleAdmin})
	if err != nil {
		t.Fatalf("CreateUser owner: %v", err)
	}
	alice, err := st.CreateUser(ctx, model.User{Username: "alice", Role: model.UserRoleUser})
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	bob, err := st.CreateUser(ctx, model.User{Username: "bob", Role: model.UserRoleUser})
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}

	ep, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID: owner.ID,
		Name:        "Shared GPU",
		BaseURL:     "http://127.0.0.1:9999/v1",
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateLLMEndpoint: %v", err)
	}
	m, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:  ep.ID,
		OwnerUserID: owner.ID,
		ModelID:     "qwen-72b",
		DisplayName: "Qwen 72B",
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateLLMModel: %v", err)
	}

	g, err := st.GrantLLMModel(ctx, alice.ID, owner.ID, m.ID)
	if err != nil {
		t.Fatalf("GrantLLMModel: %v", err)
	}
	if g.TokenLimit != 0 || g.BudgetPeriod != "" {
		t.Fatalf("new grant should default unlimited, got (%d, %q)", g.TokenLimit, g.BudgetPeriod)
	}

	// Non-owner cannot update budget.
	if _, err := st.UpdateLLMGrantBudget(ctx, bob.ID, m.ID, alice.ID, 10_000, model.BudgetPeriodDay); err == nil {
		t.Fatal("expected non-owner UpdateLLMGrantBudget to fail")
	}

	// Owner sets 10,000/day budget.
	g, err = st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, alice.ID, 10_000, model.BudgetPeriodDay)
	if err != nil {
		t.Fatalf("UpdateLLMGrantBudget: %v", err)
	}
	if g.TokenLimit != 10_000 || g.BudgetPeriod != model.BudgetPeriodDay {
		t.Fatalf("got (%d, %q), want (10000, day)", g.TokenLimit, g.BudgetPeriod)
	}

	// GetAccessibleLLMModel & ListAccessibleLLMModels carry budget metadata.
	acc, err := st.GetAccessibleLLMModel(ctx, alice.ID, m.ID)
	if err != nil {
		t.Fatalf("GetAccessibleLLMModel: %v", err)
	}
	if acc.TokenLimit != 10_000 || acc.BudgetPeriod != model.BudgetPeriodDay {
		t.Fatalf("accessible model budget mismatch: %d %q", acc.TokenLimit, acc.BudgetPeriod)
	}
	listAcc, err := st.ListAccessibleLLMModels(ctx, alice.ID)
	if err != nil || len(listAcc) != 1 || listAcc[0].TokenLimit != 10_000 || listAcc[0].BudgetPeriod != model.BudgetPeriodDay {
		t.Fatalf("ListAccessibleLLMModels budget mismatch: %+v err=%v", listAcc, err)
	}

	// Record usage on day1 (rolled up) and day2 (raw), then verify QueryGrantPeriodSpend.
	oldDay := time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC)
	currDay := time.Date(2026, 6, 10, 14, 0, 0, 0, time.UTC)
	if err := st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{
		{
			SpenderUserID:       alice.ID,
			EndpointOwnerUserID: owner.ID,
			EndpointID:          ep.ID,
			LLMModelID:          m.ID,
			BotID:               "bot-secret-name",
			Purpose:             model.UsagePurposeTurn,
			PromptTokens:        3000,
			CompletionTokens:    1000,
			Day:                 oldDay.Format("2006-01-02"),
			CreatedAt:           oldDay,
		},
		{
			SpenderUserID:       alice.ID,
			EndpointOwnerUserID: owner.ID,
			EndpointID:          ep.ID,
			LLMModelID:          m.ID,
			BotID:               "bot-secret-name",
			Purpose:             model.UsagePurposeCompaction,
			PromptTokens:        4500,
			CompletionTokens:    500,
			Day:                 currDay.Format("2006-01-02"),
			CreatedAt:           currDay,
		},
		// Owner's own spend on same model must NOT count against alice.
		{
			SpenderUserID:       owner.ID,
			EndpointOwnerUserID: owner.ID,
			EndpointID:          ep.ID,
			LLMModelID:          m.ID,
			BotID:               "owner-bot",
			Purpose:             model.UsagePurposeTurn,
			PromptTokens:        50000,
			CompletionTokens:    10000,
			Day:                 currDay.Format("2006-01-02"),
			CreatedAt:           currDay,
		},
	}); err != nil {
		t.Fatalf("InsertLLMUsageBatch: %v", err)
	}

	// Roll up oldDay into llm_usage_daily.
	if _, err := st.RollupLLMUsage(ctx, currDay); err != nil {
		t.Fatalf("RollupLLMUsage: %v", err)
	}

	// Daily spend on currDay for alice = 5000.
	_, fromDay, toDay, _, _ := model.BudgetPeriodWindow(model.BudgetPeriodDay, currDay)
	spent, err := st.QueryGrantPeriodSpend(ctx, alice.ID, m.ID, fromDay, toDay)
	if err != nil {
		t.Fatalf("QueryGrantPeriodSpend day: %v", err)
	}
	if spent != 5000 {
		t.Fatalf("day spend = %d, want 5000", spent)
	}

	// Cross-table span (oldDay in daily + currDay in raw) = 4000 + 5000 = 9000.
	spanSpent, err := st.QueryGrantPeriodSpend(ctx, alice.ID, m.ID, "2026-01-01", "2026-12-31")
	if err != nil {
		t.Fatalf("QueryGrantPeriodSpend span: %v", err)
	}
	if spanSpent != 9000 {
		t.Fatalf("span spend = %d, want 9000", spanSpent)
	}

	// Revoke and re-grant: period spend MUST NOT reset.
	if err := st.RevokeLLMModelGrant(ctx, owner.ID, m.ID, alice.ID); err != nil {
		t.Fatalf("RevokeLLMModelGrant: %v", err)
	}
	if _, err := st.GrantLLMModel(ctx, alice.ID, owner.ID, m.ID); err != nil {
		t.Fatalf("re-GrantLLMModel: %v", err)
	}
	spentAfterRegrant, err := st.QueryGrantPeriodSpend(ctx, alice.ID, m.ID, fromDay, toDay)
	if err != nil || spentAfterRegrant != 5000 {
		t.Fatalf("spend after revoke+regrant = %d (err=%v), want 5000", spentAfterRegrant, err)
	}
}

func TestOwnerSharedLLMUsagePrivacyAndAggregation(t *testing.T) {
	st := openBudgetTestStore(t)
	ctx := context.Background()

	owner, _ := st.CreateUser(ctx, model.User{Username: "owner", Role: model.UserRoleAdmin})
	alice, _ := st.CreateUser(ctx, model.User{Username: "alice", Role: model.UserRoleUser})
	bob, _ := st.CreateUser(ctx, model.User{Username: "bob", Role: model.UserRoleUser})

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	old := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	if err := st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{
		// Owner's own spend — MUST be excluded from owner shared-usage view.
		{
			SpenderUserID: owner.ID, EndpointOwnerUserID: owner.ID, LLMModelID: "m1",
			BotID: "owner-bot", Purpose: model.UsagePurposeTurn, PromptTokens: 99999, CompletionTokens: 1,
			Day: now.Format("2006-01-02"), CreatedAt: now,
		},
		// Alice across two bots + two purposes + one rolled-up day.
		{
			SpenderUserID: alice.ID, EndpointOwnerUserID: owner.ID, LLMModelID: "m1",
			BotID: "alice-secret-bot-1", TaskID: "alice-task-1", Purpose: model.UsagePurposeTurn,
			PromptTokens: 1000, CompletionTokens: 200, Day: old.Format("2006-01-02"), CreatedAt: old,
		},
		{
			SpenderUserID: alice.ID, EndpointOwnerUserID: owner.ID, LLMModelID: "m1",
			BotID: "alice-secret-bot-2", Purpose: model.UsagePurposeTurn,
			PromptTokens: 2000, CompletionTokens: 300, Day: now.Format("2006-01-02"), CreatedAt: now,
		},
		{
			SpenderUserID: alice.ID, EndpointOwnerUserID: owner.ID, LLMModelID: "m1",
			BotID: "alice-secret-bot-2", Purpose: model.UsagePurposeCompaction,
			PromptTokens: 500, CompletionTokens: 100, Day: now.Format("2006-01-02"), CreatedAt: now,
		},
		// Bob on same model.
		{
			SpenderUserID: bob.ID, EndpointOwnerUserID: owner.ID, LLMModelID: "m1",
			BotID: "bob-bot", Purpose: model.UsagePurposeVision,
			PromptTokens: 800, CompletionTokens: 50, Day: now.Format("2006-01-02"), CreatedAt: now,
		},
	}); err != nil {
		t.Fatalf("InsertLLMUsageBatch: %v", err)
	}

	if _, err := st.RollupLLMUsage(ctx, now); err != nil {
		t.Fatalf("RollupLLMUsage: %v", err)
	}

	rep, err := st.QueryOwnerSharedLLMUsage(ctx, model.OwnerSharedLLMUsageQuery{
		OwnerUserID: owner.ID,
	})
	if err != nil {
		t.Fatalf("QueryOwnerSharedLLMUsage: %v", err)
	}
	// Total excludes owner's 100,000 tokens: alice (1200 + 2300 + 600 = 4100) + bob (850) = 4950.
	if rep.Totals.TotalTokens != 4950 || rep.Totals.Calls != 4 {
		t.Fatalf("owner shared totals = %+v, want 4950 tokens / 4 calls", rep.Totals)
	}
	if len(rep.Rows) != 3 {
		t.Fatalf("expected 3 (model, grantee, purpose) rows, got %d: %+v", len(rep.Rows), rep.Rows)
	}
	// Alice's two bots for purpose=turn must be merged into a single row with 3500 tokens.
	foundAliceTurn := false
	for _, r := range rep.Rows {
		if r.GranteeUserID == alice.ID && r.Purpose == model.UsagePurposeTurn {
			foundAliceTurn = true
			if r.TotalTokens != 3500 || r.Calls != 2 {
				t.Fatalf("alice turn row = %+v, want 3500 tokens / 2 calls", r)
			}
		}
	}
	if !foundAliceTurn {
		t.Fatalf("missing alice turn row in %+v", rep.Rows)
	}
	// Non-owner gets empty report.
	otherRep, err := st.QueryOwnerSharedLLMUsage(ctx, model.OwnerSharedLLMUsageQuery{
		OwnerUserID: alice.ID,
	})
	if err != nil || otherRep.Totals.Calls != 0 {
		t.Fatalf("expected empty report for non-owner, got %+v err=%v", otherRep, err)
	}
}

func TestBudgetNoticesDedupAndRaiseReset(t *testing.T) {
	st := openBudgetTestStore(t)
	ctx := context.Background()

	owner, _ := st.CreateUser(ctx, model.User{Username: "owner", Role: model.UserRoleAdmin})
	alice, _ := st.CreateUser(ctx, model.User{Username: "alice", Role: model.UserRoleUser})
	ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: owner.ID, Name: "ep", BaseURL: "http://127.0.0.1:9999/v1", Enabled: true})
	m, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: ep.ID, OwnerUserID: owner.ID, ModelID: "m", Enabled: true})
	_, _ = st.GrantLLMModel(ctx, alice.ID, owner.ID, m.ID)
	_, _ = st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, alice.ID, 1000, model.BudgetPeriodDay)

	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	pk, _, _, _, _ := model.BudgetPeriodWindow(model.BudgetPeriodDay, now)

	first, err := st.RecordBudgetNoticeOnce(ctx, owner.ID, alice.ID, m.ID, pk, model.BudgetNoticeThresholdWarn80, 820, 1000, now)
	if err != nil || !first {
		t.Fatalf("first warn80 = %v, %v; want true, nil", first, err)
	}
	second, err := st.RecordBudgetNoticeOnce(ctx, owner.ID, alice.ID, m.ID, pk, model.BudgetNoticeThresholdWarn80, 850, 1000, now)
	if err != nil || second {
		t.Fatalf("second warn80 = %v, %v; want false, nil", second, err)
	}
	lim, err := st.RecordBudgetNoticeOnce(ctx, owner.ID, alice.ID, m.ID, pk, model.BudgetNoticeThresholdLimit, 1010, 1000, now)
	if err != nil || !lim {
		t.Fatalf("first limit = %v, %v; want true, nil", lim, err)
	}

	active, err := st.ListActiveBudgetNoticesForOwner(ctx, owner.ID, []string{pk})
	if err != nil || len(active) != 2 {
		t.Fatalf("ListActiveBudgetNoticesForOwner = %d (err=%v), want 2", len(active), err)
	}

	// Raising budget clears notice rows so fresh notices can fire later.
	if _, err := st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, alice.ID, 5000, model.BudgetPeriodDay); err != nil {
		t.Fatalf("UpdateLLMGrantBudget raise: %v", err)
	}
	active, err = st.ListActiveBudgetNoticesForOwner(ctx, owner.ID, []string{pk})
	if err != nil || len(active) != 0 {
		t.Fatalf("expected 0 active notices after raise, got %d (err=%v)", len(active), err)
	}
	again, err := st.RecordBudgetNoticeOnce(ctx, owner.ID, alice.ID, m.ID, pk, model.BudgetNoticeThresholdWarn80, 4100, 5000, now)
	if err != nil || !again {
		t.Fatalf("warn80 after raise = %v, %v; want true, nil", again, err)
	}
}

func TestBotBudgetPauseCRUDAndResetPodHistory(t *testing.T) {
	st := openBudgetTestStore(t)
	ctx := context.Background()

	owner, _ := st.CreateUser(ctx, model.User{Username: "owner", Role: model.UserRoleUser})
	pod, err := st.CreatePod(ctx, model.Pod{OwnerUserID: owner.ID, Slug: "p1", DisplayName: "P1", CreatedBy: owner.ID})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "b1", DisplayName: "B1"})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}

	resetAt := time.Date(2026, 6, 16, 0, 0, 0, 0, time.UTC)
	if err := st.UpsertBotBudgetPause(ctx, model.BotBudgetPause{
		BotID:        bot.ID,
		PodID:        pod.ID,
		SpenderID:    owner.ID,
		LLMModelID:   "m1",
		BudgetPeriod: model.BudgetPeriodDay,
		TokenLimit:   1000,
		TokensUsed:   1050,
		ResetAt:      resetAt,
	}); err != nil {
		t.Fatalf("UpsertBotBudgetPause: %v", err)
	}
	got, err := st.GetBotBudgetPause(ctx, bot.ID)
	if err != nil || got == nil || got.LLMModelID != "m1" || !got.ResetAt.Equal(resetAt) {
		t.Fatalf("GetBotBudgetPause = %+v, err=%v", got, err)
	}
	byGrant, err := st.ListBotBudgetPausesByGrant(ctx, owner.ID, "m1")
	if err != nil || len(byGrant) != 1 {
		t.Fatalf("ListBotBudgetPausesByGrant = %d, err=%v", len(byGrant), err)
	}

	// Enqueue paused_budget mailbox event with hop_count=3 and resume: hop_count must stay 3.
	ev, err := st.EnqueueMailbox(ctx, model.MailboxEvent{
		BotID:     bot.ID,
		PodID:     pod.ID,
		EventType: model.EventBotMessage,
		HopCount:  3,
		Status:    model.MailboxPausedBudget,
	})
	if err != nil {
		t.Fatalf("EnqueueMailbox: %v", err)
	}
	paused, err := st.ListBudgetPausedMailbox(ctx, bot.ID)
	if err != nil || len(paused) != 1 || paused[0].ID != ev.ID {
		t.Fatalf("ListBudgetPausedMailbox = %+v, err=%v", paused, err)
	}
	// The events and the pause end together, or neither.
	if _, err := st.db.ExecContext(ctx, `CREATE TRIGGER broken BEFORE UPDATE ON mailbox_events BEGIN SELECT RAISE(ABORT, 'broken'); END`); err != nil {
		t.Fatal(err)
	}
	read, err := st.GetBotBudgetPause(ctx, bot.ID)
	if err != nil || read == nil {
		t.Fatalf("%+v, %v", read, err)
	}
	if n, ended, err := st.EndBudgetPause(ctx, *read); err == nil || ended {
		t.Fatalf("EndBudgetPause = %d, %v, want an error", n, ended)
	}
	if got, err := st.GetBotBudgetPause(ctx, bot.ID); err != nil || got == nil {
		t.Fatalf("pause after a failed end = %+v, err=%v", got, err)
	}
	if _, err := st.db.ExecContext(ctx, `DROP TRIGGER broken`); err != nil {
		t.Fatal(err)
	}
	// One who has read the pause before it was changed neither changes nor ends it.
	changed := *read
	changed.TokensUsed++
	if ok, err := st.ReplaceBotBudgetPause(ctx, *read, changed); err != nil || !ok {
		t.Fatalf("ReplaceBotBudgetPause = %v, %v", ok, err)
	}
	if ok, err := st.ReplaceBotBudgetPause(ctx, *read, *read); err != nil || ok {
		t.Fatalf("ReplaceBotBudgetPause of an old copy = %v, %v", ok, err)
	}
	if n, ended, err := st.EndBudgetPause(ctx, *read); err != nil || ended || n != 0 {
		t.Fatalf("EndBudgetPause of an old copy = %d, %v, %v", n, ended, err)
	}
	if got, err := st.GetBotBudgetPause(ctx, bot.ID); err != nil || got == nil || *got != changed {
		t.Fatalf("pause = %+v, %v, want %+v", got, err, changed)
	}
	n, ended, err := st.EndBudgetPause(ctx, changed)
	if err != nil || n != 1 || !ended {
		t.Fatalf("EndBudgetPause = %d, %v, err=%v", n, ended, err)
	}
	if ok, err := st.ReplaceBotBudgetPause(ctx, changed, changed); err != nil || ok {
		t.Fatalf("ReplaceBotBudgetPause after the end = %v, %v", ok, err)
	}
	if got, err := st.GetBotBudgetPause(ctx, bot.ID); err != nil || got != nil {
		t.Fatalf("pause after its end = %+v, err=%v", got, err)
	}
	claimed, err := st.ClaimNextMailbox(ctx, bot.ID)
	if err != nil || claimed == nil || claimed.HopCount != 3 {
		t.Fatalf("claimed resumed event = %+v, err=%v; want hop_count=3", claimed, err)
	}

	// ResetPodHistory clears bot_budget_pauses cleanly.
	if err := st.UpsertBotBudgetPause(ctx, model.BotBudgetPause{BotID: bot.ID, PodID: pod.ID, SpenderID: owner.ID, LLMModelID: "m1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.ResetPodHistory(ctx, pod.ID); err != nil {
		t.Fatalf("ResetPodHistory: %v", err)
	}
	afterReset, err := st.GetBotBudgetPause(ctx, bot.ID)
	if err != nil || afterReset != nil {
		t.Fatalf("expected nil pause after ResetPodHistory, got %+v, err=%v", afterReset, err)
	}
}

func TestGrantBudgetSchemaMigrationFromLegacyTable(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "legacy.db")

	// Simulate an existing pre-Stage-2 database where user_llm_grants lacks
	// token_limit and budget_period columns.
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open initial: %v", err)
	}
	// Drop and recreate user_llm_grants without the new columns, then reopen.
	if _, err := st.db.Exec(`DROP TABLE user_llm_grants`); err != nil {
		t.Fatalf("drop table: %v", err)
	}
	if _, err := st.db.Exec(`CREATE TABLE user_llm_grants (
		id TEXT PRIMARY KEY,
		grantee_user_id TEXT NOT NULL,
		grantor_user_id TEXT NOT NULL,
		llm_model_id TEXT NOT NULL,
		created_at INTEGER NOT NULL DEFAULT 0,
		UNIQUE(grantee_user_id, llm_model_id)
	)`); err != nil {
		t.Fatalf("create legacy user_llm_grants: %v", err)
	}
	_ = st.Close()

	reopened, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen legacy db: %v", err)
	}
	defer reopened.Close()

	// Verify the new columns exist and default to (0, '').
	var tok int64
	var per string
	if _, err := reopened.db.Exec(`INSERT INTO user_llm_grants (id, grantee_user_id, grantor_user_id, llm_model_id, created_at) VALUES ('g1','u1','u2','m1',1)`); err != nil {
		t.Fatalf("insert into migrated table: %v", err)
	}
	if err := reopened.db.QueryRow(`SELECT token_limit, budget_period FROM user_llm_grants WHERE id = 'g1'`).Scan(&tok, &per); err != nil {
		t.Fatalf("select new columns: %v", err)
	}
	if tok != 0 || per != "" {
		t.Fatalf("got (%d, %q), want (0, '')", tok, per)
	}
}
