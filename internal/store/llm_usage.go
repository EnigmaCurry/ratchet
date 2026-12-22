package store

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

const (
	llmUsageRetentionDays = 30
	llmUsageRollupBatch   = 5000
	// maxReasonableDurationMS bounds per-call duration_ms stored in the ledger
	// (24 hours) so SUM(duration_ms) cannot overflow int64 either.
	maxReasonableDurationMS int64 = 24 * 60 * 60 * 1000
)

// clampLedgerTokenCount enforces [0, model.MaxReasonableTokensPerCall] as
// defense in depth at the storage boundary (clamping rather than dropping rows).
//
// Overflow arithmetic: signed 64-bit MAX is 9,223,372,036,854,775,807 (~9.22e18).
// With every inserted row capped at 100,000,000 (1e8) tokens, overflowing SQLite
// SUM(prompt_tokens) or SUM(completion_tokens) would require > 9.22e10 (over 92
// billion) max-cap calls — more than 2.9 million max-cap calls/sec continuously
// for 1,000 years. Similarly, duration_ms capped at 8.64e7 ms requires > 1e11
// calls to overflow. In Go, usageAcc additionally uses saturating int64 addition
// so TotalTokens = prompt + completion can never wrap negative.
func clampLedgerTokenCount(v int64) int64 {
	if v < 0 {
		return 0
	}
	if v > model.MaxReasonableTokensPerCall {
		return model.MaxReasonableTokensPerCall
	}
	return v
}

func clampLedgerDurationMS(v int64) int64 {
	if v < 0 {
		return 0
	}
	if v > maxReasonableDurationMS {
		return maxReasonableDurationMS
	}
	return v
}

func satAddInt64(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	if b < 0 && a < math.MinInt64-b {
		return math.MinInt64
	}
	return a + b
}

// InsertLLMUsageBatch appends one or more raw token usage ledger entries in a
// single SQLite transaction. It stores counts and IDs only (never names or
// message content).
func (s *SQLiteStore) InsertLLMUsageBatch(ctx context.Context, events []model.LLMUsageEvent) error {
	if len(events) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx,
		`INSERT INTO llm_usage_events (
			spender_user_id, endpoint_owner_user_id, endpoint_id, llm_model_id,
			bot_id, task_id, purpose, priority,
			prompt_tokens, completion_tokens, cached_prompt_tokens,
			estimated, duration_ms, day, created_at
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
	)
	if err != nil {
		return err
	}
	defer stmt.Close()

	now := nowUTC()
	for _, ev := range events {
		spender := strings.TrimSpace(ev.SpenderUserID)
		modelID := strings.TrimSpace(ev.LLMModelID)
		if spender == "" || modelID == "" {
			continue
		}
		created := ev.CreatedAt.UTC()
		if created.IsZero() {
			created = now
		}
		day := strings.TrimSpace(ev.Day)
		if day == "" {
			day = created.Format("2006-01-02")
		}
		purpose := strings.TrimSpace(ev.Purpose)
		if purpose == "" {
			purpose = model.UsagePurposeTurn
		}
		promptTok := clampLedgerTokenCount(ev.PromptTokens)
		compTok := clampLedgerTokenCount(ev.CompletionTokens)
		durMS := clampLedgerDurationMS(ev.DurationMS)
		var cachedArg any
		if ev.CachedPromptTokens != nil {
			v := clampLedgerTokenCount(*ev.CachedPromptTokens)
			if v > promptTok {
				v = promptTok
			}
			cachedArg = v
		}
		if _, err := stmt.ExecContext(ctx,
			spender,
			strings.TrimSpace(ev.EndpointOwnerUserID),
			strings.TrimSpace(ev.EndpointID),
			modelID,
			strings.TrimSpace(ev.BotID),
			strings.TrimSpace(ev.TaskID),
			purpose,
			int(ev.Priority),
			promptTok,
			compTok,
			cachedArg,
			boolInt(ev.Estimated),
			durMS,
			day,
			toNanos(created),
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// QueryUserLLMUsage aggregates a spender's own usage across llm_usage_daily
// and llm_usage_events (strictly disjoint tables), returning IDs and counts
// only. Callers resolve model and bot display labels at read time.
func (s *SQLiteStore) QueryUserLLMUsage(ctx context.Context, q model.LLMUsageQuery) (model.LLMUsageStoreReport, error) {
	spender := strings.TrimSpace(q.SpenderUserID)
	if spender == "" {
		return model.LLMUsageStoreReport{
			ByModel:   []model.LLMUsageModelRow{},
			ByBot:     []model.LLMUsageBotRow{},
			ByPurpose: []model.LLMUsagePurposeRow{},
			ByDay:     []model.LLMUsageDayRow{},
		}, nil
	}

	buildWhere := func(alias string) (string, []any) {
		var clauses []string
		var args []any
		clauses = append(clauses, alias+".spender_user_id = ?")
		args = append(args, spender)
		if d := strings.TrimSpace(q.FromDay); d != "" {
			clauses = append(clauses, alias+".day >= ?")
			args = append(args, d)
		}
		if d := strings.TrimSpace(q.ToDay); d != "" {
			clauses = append(clauses, alias+".day <= ?")
			args = append(args, d)
		}
		if mid := strings.TrimSpace(q.LLMModelID); mid != "" {
			clauses = append(clauses, alias+".llm_model_id = ?")
			args = append(args, mid)
		}
		return strings.Join(clauses, " AND "), args
	}

	dailyWhere, dailyArgs := buildWhere("d")
	rawWhere, rawArgs := buildWhere("e")

	// Read both strictly disjoint tables inside a single read-only transaction
	// so concurrent RollupLLMUsage commits cannot double-count or omit a batch,
	// while avoiding an outer GROUP BY over UNION ALL (which forces SQLite to
	// materialize all raw rows into a temp B-tree).
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return model.LLMUsageStoreReport{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var totalAcc usageAcc
	byModel := map[string]*modelUsageAcc{}
	byBot := map[string]*usageAcc{}
	byPurpose := map[string]*usageAcc{}
	byDay := map[string]*usageAcc{}

	foldRows := func(rows *sql.Rows) error {
		defer rows.Close()
		for rows.Next() {
			var day, modelID, ownerID, botID, purpose string
			var calls, estCalls, promptTok, compTok, cachedTok, cachedCalls, durMS int64
			if err := rows.Scan(
				&day, &modelID, &ownerID, &botID, &purpose,
				&calls, &estCalls, &promptTok, &compTok, &cachedTok, &cachedCalls, &durMS,
			); err != nil {
				return err
			}
			totalAcc.add(calls, estCalls, promptTok, compTok, cachedTok, cachedCalls, durMS)

			ma := byModel[modelID]
			if ma == nil {
				ma = &modelUsageAcc{ownerID: ownerID}
				byModel[modelID] = ma
			} else if ma.ownerID == "" && ownerID != "" {
				ma.ownerID = ownerID
			}
			ma.add(calls, estCalls, promptTok, compTok, cachedTok, cachedCalls, durMS)

			ba := byBot[botID]
			if ba == nil {
				ba = &usageAcc{}
				byBot[botID] = ba
			}
			ba.add(calls, estCalls, promptTok, compTok, cachedTok, cachedCalls, durMS)

			pa := byPurpose[purpose]
			if pa == nil {
				pa = &usageAcc{}
				byPurpose[purpose] = pa
			}
			pa.add(calls, estCalls, promptTok, compTok, cachedTok, cachedCalls, durMS)

			da := byDay[day]
			if da == nil {
				da = &usageAcc{}
				byDay[day] = da
			}
			da.add(calls, estCalls, promptTok, compTok, cachedTok, cachedCalls, durMS)
		}
		return rows.Err()
	}

	// 1. Permanent UTC daily rollups (already at rollup grain — no GROUP BY).
	dailyQuery := `
		SELECT d.day, d.llm_model_id, d.endpoint_owner_user_id, d.bot_id, d.purpose,
		       d.call_count, d.estimated_calls,
		       d.prompt_tokens, d.completion_tokens,
		       d.cached_prompt_tokens, d.cached_reported_calls,
		       d.duration_ms
		  FROM llm_usage_daily d
		 WHERE ` + dailyWhere
	dailyRows, err := tx.QueryContext(ctx, dailyQuery, dailyArgs...)
	if err != nil {
		return model.LLMUsageStoreReport{}, err
	}
	if err := foldRows(dailyRows); err != nil {
		return model.LLMUsageStoreReport{}, err
	}

	// 2. Raw 30-day events grouped in exact idx_llm_usage_events_spender order
	//    (spender_user_id, day, llm_model_id, bot_id, purpose) so SQLite
	//    streams the GROUP BY without a temp B-tree.
	rawQuery := `
		SELECT e.day, e.llm_model_id, MAX(e.endpoint_owner_user_id), e.bot_id, e.purpose,
		       COUNT(*),
		       SUM(e.estimated),
		       SUM(e.prompt_tokens),
		       SUM(e.completion_tokens),
		       SUM(COALESCE(e.cached_prompt_tokens, 0)),
		       SUM(CASE WHEN e.cached_prompt_tokens IS NOT NULL THEN 1 ELSE 0 END),
		       SUM(e.duration_ms)
		  FROM llm_usage_events e
		 WHERE ` + rawWhere + `
		 GROUP BY e.day, e.llm_model_id, e.bot_id, e.purpose`
	rawRows, err := tx.QueryContext(ctx, rawQuery, rawArgs...)
	if err != nil {
		return model.LLMUsageStoreReport{}, err
	}
	if err := foldRows(rawRows); err != nil {
		return model.LLMUsageStoreReport{}, err
	}

	report := model.LLMUsageStoreReport{
		Totals:    totalAcc.toTotals(),
		ByModel:   make([]model.LLMUsageModelRow, 0, len(byModel)),
		ByBot:     make([]model.LLMUsageBotRow, 0, len(byBot)),
		ByPurpose: make([]model.LLMUsagePurposeRow, 0, len(byPurpose)),
		ByDay:     make([]model.LLMUsageDayRow, 0, len(byDay)),
	}
	for mid, ma := range byModel {
		report.ByModel = append(report.ByModel, model.LLMUsageModelRow{
			LLMModelID:          mid,
			EndpointOwnerUserID: ma.ownerID,
			LLMUsageTotals:      ma.toTotals(),
		})
	}
	sort.Slice(report.ByModel, func(i, j int) bool {
		if report.ByModel[i].TotalTokens != report.ByModel[j].TotalTokens {
			return report.ByModel[i].TotalTokens > report.ByModel[j].TotalTokens
		}
		return report.ByModel[i].LLMModelID < report.ByModel[j].LLMModelID
	})

	for bid, ba := range byBot {
		report.ByBot = append(report.ByBot, model.LLMUsageBotRow{
			BotID:          bid,
			LLMUsageTotals: ba.toTotals(),
		})
	}
	sort.Slice(report.ByBot, func(i, j int) bool {
		if report.ByBot[i].TotalTokens != report.ByBot[j].TotalTokens {
			return report.ByBot[i].TotalTokens > report.ByBot[j].TotalTokens
		}
		return report.ByBot[i].BotID < report.ByBot[j].BotID
	})

	for p, pa := range byPurpose {
		report.ByPurpose = append(report.ByPurpose, model.LLMUsagePurposeRow{
			Purpose:        p,
			LLMUsageTotals: pa.toTotals(),
		})
	}
	sort.Slice(report.ByPurpose, func(i, j int) bool {
		if report.ByPurpose[i].TotalTokens != report.ByPurpose[j].TotalTokens {
			return report.ByPurpose[i].TotalTokens > report.ByPurpose[j].TotalTokens
		}
		return report.ByPurpose[i].Purpose < report.ByPurpose[j].Purpose
	})

	for d, da := range byDay {
		report.ByDay = append(report.ByDay, model.LLMUsageDayRow{
			Day:            d,
			LLMUsageTotals: da.toTotals(),
		})
	}
	sort.Slice(report.ByDay, func(i, j int) bool {
		return report.ByDay[i].Day < report.ByDay[j].Day
	})

	return report, nil
}

type usageAcc struct {
	calls       int64
	estCalls    int64
	promptTok   int64
	compTok     int64
	cachedTok   int64
	cachedCalls int64
	durMS       int64
}

type modelUsageAcc struct {
	usageAcc
	ownerID string
}

func (a *usageAcc) add(calls, estCalls, promptTok, compTok, cachedTok, cachedCalls, durMS int64) {
	a.calls = satAddInt64(a.calls, calls)
	a.estCalls = satAddInt64(a.estCalls, estCalls)
	a.promptTok = satAddInt64(a.promptTok, promptTok)
	a.compTok = satAddInt64(a.compTok, compTok)
	a.cachedTok = satAddInt64(a.cachedTok, cachedTok)
	a.cachedCalls = satAddInt64(a.cachedCalls, cachedCalls)
	a.durMS = satAddInt64(a.durMS, durMS)
}

func (a *usageAcc) toTotals() model.LLMUsageTotals {
	var cachedPtr *int64
	if a.cachedCalls > 0 {
		v := a.cachedTok
		cachedPtr = &v
	}
	return model.LLMUsageTotals{
		Calls:               a.calls,
		EstimatedCalls:      a.estCalls,
		PromptTokens:        a.promptTok,
		CompletionTokens:    a.compTok,
		TotalTokens:         satAddInt64(a.promptTok, a.compTok),
		CachedPromptTokens:  cachedPtr,
		CachedReportedCalls: a.cachedCalls,
		DurationMS:          a.durMS,
	}
}

// RollupLLMUsage rolls raw llm_usage_events older than 30 full UTC days into
// llm_usage_daily and deletes the rolled raw rows in the same SQLite
// transaction per batch. It is strictly idempotent and crash-safe: aborting
// before commit leaves the batch untouched in llm_usage_events; after commit,
// the rolled rows are gone and cannot be re-counted.
func (s *SQLiteStore) RollupLLMUsage(ctx context.Context, now time.Time) (model.LLMUsageRollupResult, error) {
	return s.rollupLLMUsageWithHook(ctx, now, llmUsageRollupBatch, nil)
}

func (s *SQLiteStore) rollupLLMUsageWithHook(ctx context.Context, now time.Time, batchSize int, beforeCommit func(day string, batchIdx int) error) (model.LLMUsageRollupResult, error) {
	if now.IsZero() {
		now = nowUTC()
	}
	if batchSize <= 0 {
		batchSize = llmUsageRollupBatch
	}
	cutoffDay := now.UTC().AddDate(0, 0, -llmUsageRetentionDays).Format("2006-01-02")

	var res model.LLMUsageRollupResult
	daysSeen := map[string]bool{}
	batchIdx := 0

	for {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return res, err
		}

		// Pick the oldest eligible UTC day (< cutoffDay) and at most batchSize
		// rows by ascending id so each transaction stays small and bounded.
		var targetDay string
		err = tx.QueryRowContext(ctx,
			`SELECT day FROM llm_usage_events WHERE day < ? ORDER BY day ASC, id ASC LIMIT 1`,
			cutoffDay,
		).Scan(&targetDay)
		if err != nil {
			_ = tx.Rollback()
			if err == sql.ErrNoRows {
				return res, nil
			}
			return res, err
		}

		var maxID int64
		var batchCount int64
		if err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(id), 0), COUNT(*)
			   FROM (SELECT id FROM llm_usage_events WHERE day = ? ORDER BY id ASC LIMIT ?)`,
			targetDay, batchSize,
		).Scan(&maxID, &batchCount); err != nil {
			_ = tx.Rollback()
			return res, err
		}
		if batchCount == 0 {
			_ = tx.Rollback()
			return res, nil
		}

		if _, err := tx.ExecContext(ctx,
			`INSERT INTO llm_usage_daily (
				day, spender_user_id, endpoint_owner_user_id, endpoint_id,
				llm_model_id, bot_id, purpose,
				call_count, estimated_calls, prompt_tokens, completion_tokens,
				cached_prompt_tokens, cached_reported_calls, duration_ms
			)
			SELECT day, spender_user_id,
			       MAX(endpoint_owner_user_id), MAX(endpoint_id),
			       llm_model_id, bot_id, purpose,
			       COUNT(*),
			       SUM(estimated),
			       SUM(prompt_tokens),
			       SUM(completion_tokens),
			       SUM(COALESCE(cached_prompt_tokens, 0)),
			       SUM(CASE WHEN cached_prompt_tokens IS NOT NULL THEN 1 ELSE 0 END),
			       SUM(duration_ms)
			  FROM llm_usage_events
			 WHERE day = ? AND id <= ?
			 GROUP BY day, spender_user_id, llm_model_id, bot_id, purpose
			ON CONFLICT(day, spender_user_id, llm_model_id, bot_id, purpose) DO UPDATE SET
				endpoint_owner_user_id = COALESCE(NULLIF(excluded.endpoint_owner_user_id, ''), llm_usage_daily.endpoint_owner_user_id),
				endpoint_id            = COALESCE(NULLIF(excluded.endpoint_id, ''), llm_usage_daily.endpoint_id),
				call_count             = llm_usage_daily.call_count + excluded.call_count,
				estimated_calls        = llm_usage_daily.estimated_calls + excluded.estimated_calls,
				prompt_tokens          = llm_usage_daily.prompt_tokens + excluded.prompt_tokens,
				completion_tokens      = llm_usage_daily.completion_tokens + excluded.completion_tokens,
				cached_prompt_tokens   = llm_usage_daily.cached_prompt_tokens + excluded.cached_prompt_tokens,
				cached_reported_calls  = llm_usage_daily.cached_reported_calls + excluded.cached_reported_calls,
				duration_ms            = llm_usage_daily.duration_ms + excluded.duration_ms`,
			targetDay, maxID,
		); err != nil {
			_ = tx.Rollback()
			return res, fmt.Errorf("store: rollup upsert day %s: %w", targetDay, err)
		}

		delRes, err := tx.ExecContext(ctx,
			`DELETE FROM llm_usage_events WHERE day = ? AND id <= ?`,
			targetDay, maxID,
		)
		if err != nil {
			_ = tx.Rollback()
			return res, fmt.Errorf("store: rollup delete day %s: %w", targetDay, err)
		}
		deleted, _ := delRes.RowsAffected()

		if beforeCommit != nil {
			if herr := beforeCommit(targetDay, batchIdx); herr != nil {
				_ = tx.Rollback()
				return res, herr
			}
		}

		if err := tx.Commit(); err != nil {
			return res, fmt.Errorf("store: rollup commit day %s: %w", targetDay, err)
		}

		batchIdx++
		res.RawRowsRolled += deleted
		if !daysSeen[targetDay] {
			daysSeen[targetDay] = true
			res.DaysProcessed++
		}
	}
}
