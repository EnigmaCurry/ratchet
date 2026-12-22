package store

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// Concurrent RollupLLMUsage + InsertLLMUsageBatch + QueryUserLLMUsage under -race.
func TestLedgerSec_ConcurrentRollupInsertQueryRace(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "concurrent-rollup.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var batch []model.LLMUsageEvent
	for i := 0; i < 600; i++ {
		ts := now.AddDate(0, 0, -(31 + (i % 10)))
		batch = append(batch, model.LLMUsageEvent{
			SpenderUserID: "u1", LLMModelID: fmt.Sprintf("m-%d", i%3), BotID: fmt.Sprintf("b-%d", i%4),
			Purpose: model.UsagePurposeTurn, PromptTokens: 100, CompletionTokens: 25, DurationMS: 10,
			Day: ts.Format("2006-01-02"), CreatedAt: ts,
		})
	}
	if err := st.InsertLLMUsageBatch(ctx, batch); err != nil {
		t.Fatal(err)
	}
	before, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: "u1"})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	const extra = 30
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < extra; i++ {
			if err := st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{{
				SpenderUserID: "u1", LLMModelID: "m-0", BotID: "b-0",
				Purpose: model.UsagePurposeTurn, PromptTokens: 100, CompletionTokens: 25, DurationMS: 10,
				Day: now.Format("2006-01-02"), CreatedAt: now,
			}}); err != nil {
				t.Errorf("concurrent insert %d: %v", i, err)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 15; i++ {
			rep, qerr := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: "u1"})
			if qerr != nil {
				t.Errorf("concurrent query %d: %v", i, qerr)
				return
			}
			if rep.Totals.Calls < before.Totals.Calls {
				t.Errorf("concurrent query saw dropped rows during rollup: %d < %d", rep.Totals.Calls, before.Totals.Calls)
			}
		}
	}()

	res, err := st.rollupLLMUsageWithHook(ctx, now, 50, nil)
	if err != nil {
		t.Fatalf("rollup: %v", err)
	}
	wg.Wait()

	after, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	if res.RawRowsRolled != 600 || after.Totals.Calls != before.Totals.Calls+extra || after.Totals.TotalTokens != before.Totals.TotalTokens+extra*125 {
		t.Fatalf("concurrent rollup mismatch: rolled=%+v before=%+v after=%+v", res, before.Totals, after.Totals)
	}
}

// Exact UTC midnight boundary + hostile overflow defense in depth + many rows at cap.
func TestLedgerSec_RollupUTCMidnightBoundaryAndOverflow(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "utc-boundary.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 6, 1, 0, 0, 1, 0, time.UTC) // cutoffDay = 2026-05-02
	justBefore := time.Date(2026, 5, 1, 23, 59, 59, 0, time.UTC)
	exactCutoff := time.Date(2026, 5, 2, 0, 0, 0, 0, time.UTC)

	if err := st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{
		{SpenderUserID: "u1", LLMModelID: "m1", Purpose: model.UsagePurposeTurn, PromptTokens: 10, CompletionTokens: 5, CreatedAt: justBefore},
		{SpenderUserID: "u1", LLMModelID: "m1", Purpose: model.UsagePurposeTurn, PromptTokens: 20, CompletionTokens: 7, CreatedAt: exactCutoff},
	}); err != nil {
		t.Fatal(err)
	}

	res, err := st.RollupLLMUsage(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if res.RawRowsRolled != 1 || res.DaysProcessed != 1 {
		t.Fatalf("UTC boundary rollup = %+v, want 1 row / 1 day (only 2026-05-01)", res)
	}
	var rawLeft int
	_ = st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM llm_usage_events WHERE day = '2026-05-02'`).Scan(&rawLeft)
	if rawLeft != 1 {
		t.Fatalf("exact cutoff day 2026-05-02 should remain raw, got %d", rawLeft)
	}

	// Defense in depth: InsertLLMUsageBatch clamps hostile 9e18 rows to MaxReasonableTokensPerCall
	// (never dropping them) and clamps cached <= prompt even when prompt == 0.
	oldDay := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	hugeCached := int64(9000000000000000000)
	if err := st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{
		{SpenderUserID: "u-ovf", LLMModelID: "m1", Purpose: model.UsagePurposeTurn, PromptTokens: 9000000000000000000, CompletionTokens: 9000000000000000000, CachedPromptTokens: &hugeCached, CreatedAt: oldDay},
		{SpenderUserID: "u-ovf", LLMModelID: "m1", Purpose: model.UsagePurposeTurn, PromptTokens: 9000000000000000000, CompletionTokens: 1, CreatedAt: oldDay},
		{SpenderUserID: "u-ovf", LLMModelID: "m1", Purpose: model.UsagePurposeTurn, PromptTokens: 0, CompletionTokens: 10, CachedPromptTokens: &hugeCached, CreatedAt: oldDay},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RollupLLMUsage(ctx, now); err != nil {
		t.Fatalf("rollup overflowed despite defense-in-depth cap: %v", err)
	}
	repOvf, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: "u-ovf"})
	if err != nil {
		t.Fatalf("post-rollup query failed: %v", err)
	}
	wantPrompt := 2 * model.MaxReasonableTokensPerCall
	wantComp := model.MaxReasonableTokensPerCall + 11
	if repOvf.Totals.Calls != 3 || repOvf.Totals.PromptTokens != wantPrompt || repOvf.Totals.CompletionTokens != wantComp {
		t.Fatalf("unexpected clamped totals: got %+v, want calls=3 prompt=%d comp=%d", repOvf.Totals, wantPrompt, wantComp)
	}
	if repOvf.Totals.CachedPromptTokens == nil || *repOvf.Totals.CachedPromptTokens != model.MaxReasonableTokensPerCall {
		t.Fatalf("expected cached clamped to %d (row1) + 0 (row3), got %v", model.MaxReasonableTokensPerCall, repOvf.Totals.CachedPromptTokens)
	}

	// Many rows at the maximum cap (500 rows across raw + rolled days) must sum cleanly without overflow.
	const capRows = 500
	capBatch := make([]model.LLMUsageEvent, 0, capRows)
	for i := 0; i < capRows; i++ {
		ts := oldDay
		if i >= capRows/2 {
			ts = now
		}
		c := model.MaxReasonableTokensPerCall
		capBatch = append(capBatch, model.LLMUsageEvent{
			SpenderUserID:      "u-many-cap",
			LLMModelID:         "m-cap",
			Purpose:            model.UsagePurposeTurn,
			PromptTokens:       model.MaxReasonableTokensPerCall,
			CompletionTokens:   model.MaxReasonableTokensPerCall,
			CachedPromptTokens: &c,
			DurationMS:         maxReasonableDurationMS,
			CreatedAt:          ts,
		})
	}
	if err := st.InsertLLMUsageBatch(ctx, capBatch); err != nil {
		t.Fatalf("insert %d max-cap rows: %v", capRows, err)
	}
	if _, err := st.RollupLLMUsage(ctx, now); err != nil {
		t.Fatalf("rollup %d max-cap rows: %v", capRows, err)
	}
	repCap, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: "u-many-cap"})
	if err != nil {
		t.Fatalf("query %d max-cap rows: %v", capRows, err)
	}
	wantEach := int64(capRows) * model.MaxReasonableTokensPerCall
	if repCap.Totals.Calls != capRows || repCap.Totals.PromptTokens != wantEach || repCap.Totals.CompletionTokens != wantEach || repCap.Totals.TotalTokens != 2*wantEach {
		t.Fatalf("many-cap totals mismatch: %+v", repCap.Totals)
	}

	// Saturating addition in usageAcc never wraps negative even at MaxInt64.
	var acc usageAcc
	acc.add(1, 0, math.MaxInt64-10, math.MaxInt64-10, 0, 0, 0)
	acc.add(1, 0, 100, 100, 0, 0, 0)
	tot := acc.toTotals()
	if tot.PromptTokens != math.MaxInt64 || tot.CompletionTokens != math.MaxInt64 || tot.TotalTokens != math.MaxInt64 {
		t.Fatalf("usageAcc did not saturate cleanly: %+v", tot)
	}
}
