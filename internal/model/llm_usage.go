package model

import (
	"strings"
	"time"
)

// LLM usage purpose values recorded by llm.Router for each of the 7 routed
// completion call sites.
const (
	UsagePurposeTurn         = "turn"
	UsagePurposeCompaction   = "compaction"
	UsagePurposeVision       = "vision"
	UsagePurposeTaskTitle    = "task_title"
	UsagePurposeVoiceSummary = "voice_summary"
	UsagePurposeTTSText      = "tts_text"
)

// BotUsageIDs splits a bot (real bot or child task) into the parent bot ID and
// optional task ID stored on a ledger row. Display names are never stored.
func BotUsageIDs(bot Bot) (botID, taskID string) {
	if bot.IsTask() {
		return strings.TrimSpace(bot.ParentBotID), strings.TrimSpace(bot.ID)
	}
	return strings.TrimSpace(bot.ID), ""
}

// LLMUsageEvent is one raw per-call ledger entry stored in llm_usage_events.
// It intentionally contains counts and IDs only — never prompts, completions,
// display names, bot names, or Pod names.
type LLMUsageEvent struct {
	ID                  int64     `json:"id,omitempty"`
	SpenderUserID       string    `json:"spender_user_id"`
	EndpointOwnerUserID string    `json:"endpoint_owner_user_id"`
	EndpointID          string    `json:"endpoint_id"`
	LLMModelID          string    `json:"llm_model_id"`
	BotID               string    `json:"bot_id,omitempty"`  // parent bot ID for tasks
	TaskID              string    `json:"task_id,omitempty"` // non-empty only for child tasks
	Purpose             string    `json:"purpose"`
	Priority            Priority  `json:"priority"`
	PromptTokens        int64     `json:"prompt_tokens"`
	CompletionTokens    int64     `json:"completion_tokens"`
	CachedPromptTokens  *int64    `json:"cached_prompt_tokens,omitempty"` // nil = unknown / not reported
	Estimated           bool      `json:"estimated"`
	DurationMS          int64     `json:"duration_ms"`
	Day                 string    `json:"day"` // UTC YYYY-MM-DD
	CreatedAt           time.Time `json:"created_at"`
}

// LLMUsageQuery filters own-usage aggregation over llm_usage_daily and
// llm_usage_events. FromDay and ToDay are inclusive UTC YYYY-MM-DD strings
// (empty means unbounded on that end).
type LLMUsageQuery struct {
	SpenderUserID string
	FromDay       string
	ToDay         string
	LLMModelID    string
}

// LLMUsageTotals aggregates token and call counters. CachedPromptTokens is nil
// when no call in the aggregate reported cached prompt tokens. TotalTokens is
// PromptTokens + CompletionTokens (cached prompt tokens are already included in
// PromptTokens and counted at full weight in v1).
type LLMUsageTotals struct {
	Calls               int64  `json:"calls"`
	EstimatedCalls      int64  `json:"estimated_calls"`
	PromptTokens        int64  `json:"prompt_tokens"`
	CompletionTokens    int64  `json:"completion_tokens"`
	TotalTokens         int64  `json:"total_tokens"`
	CachedPromptTokens  *int64 `json:"cached_prompt_tokens"`
	CachedReportedCalls int64  `json:"cached_reported_calls"`
	DurationMS          int64  `json:"duration_ms"`
}

// LLMUsageModelRow is a store-level per-model aggregate (IDs and counts only).
type LLMUsageModelRow struct {
	LLMModelID          string `json:"llm_model_id"`
	EndpointOwnerUserID string `json:"endpoint_owner_user_id,omitempty"`
	LLMUsageTotals
}

// LLMUsageBotRow is a store-level per-bot aggregate (IDs and counts only).
type LLMUsageBotRow struct {
	BotID string `json:"bot_id"`
	LLMUsageTotals
}

// LLMUsagePurposeRow is a store-level per-purpose aggregate.
type LLMUsagePurposeRow struct {
	Purpose string `json:"purpose"`
	LLMUsageTotals
}

// LLMUsageDayRow is a store-level per-UTC-day aggregate.
type LLMUsageDayRow struct {
	Day string `json:"day"`
	LLMUsageTotals
}

// LLMUsageStoreReport is the raw ID-keyed aggregation returned by Store.QueryUserLLMUsage.
type LLMUsageStoreReport struct {
	Totals    LLMUsageTotals       `json:"totals"`
	ByModel   []LLMUsageModelRow   `json:"by_model"`
	ByBot     []LLMUsageBotRow     `json:"by_bot"`
	ByPurpose []LLMUsagePurposeRow `json:"by_purpose"`
	ByDay     []LLMUsageDayRow     `json:"by_day"`
}

// LLMUsageRollupResult summarizes a RollupLLMUsage pass.
type LLMUsageRollupResult struct {
	RawRowsRolled int64
	DaysProcessed int
}
