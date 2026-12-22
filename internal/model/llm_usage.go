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

	// MaxReasonableTokensPerCall is the sanity ceiling for any single token
	// counter (prompt, completion, or cached prompt tokens) reported by an
	// upstream LLM endpoint for one call. Provider counts below 0 or above this
	// cap are treated as untrusted at the parse boundary (falling back to local
	// estimation), and InsertLLMUsageBatch enforces the same cap as defense in
	// depth so SQLite SUM() cannot overflow int64.
	MaxReasonableTokensPerCall int64 = 100_000_000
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

// AccountLLMUsageModelView is one read-time-resolved per-model row returned by
// GET /api/account/llm/usage and `ratchet llm usage`. It never exposes grantor
// endpoint URLs, headers, keys, or owner user IDs.
type AccountLLMUsageModelView struct {
	LLMModelID  string `json:"llm_model_id"`
	ModelLabel  string `json:"model_label"`
	ModelWireID string `json:"model_wire_id,omitempty"`
	Shared      bool   `json:"shared,omitempty"`
	SharedBy    string `json:"shared_by,omitempty"`
	Unavailable bool   `json:"unavailable,omitempty"`
	Deleted     bool   `json:"deleted,omitempty"`
	LLMUsageTotals
}

// AccountLLMUsageBotView is one read-time-resolved per-bot row returned by
// GET /api/account/llm/usage and `ratchet llm usage`. Locked encrypted Pods
// omit bot/Pod names to preserve zero-knowledge redaction.
type AccountLLMUsageBotView struct {
	BotID           string `json:"bot_id"`
	BotName         string `json:"bot_name"`
	PodID           string `json:"pod_id,omitempty"`
	PodSlug         string `json:"pod_slug,omitempty"`
	PodName         string `json:"pod_name,omitempty"`
	Deleted         bool   `json:"deleted,omitempty"`
	EncryptedLocked bool   `json:"encrypted_locked,omitempty"`
	LLMUsageTotals
}

// AccountLLMUsageResponse is returned by GET /api/account/llm/usage and
// `ratchet llm usage --json` (Stage 1: caller's own spend only).
type AccountLLMUsageResponse struct {
	Range     string                     `json:"range"`
	From      string                     `json:"from,omitempty"`
	To        string                     `json:"to,omitempty"`
	Totals    LLMUsageTotals             `json:"totals"`
	ByModel   []AccountLLMUsageModelView `json:"by_model"`
	ByBot     []AccountLLMUsageBotView   `json:"by_bot"`
	ByPurpose []LLMUsagePurposeRow       `json:"by_purpose"`
	ByDay     []LLMUsageDayRow           `json:"by_day"`
}

// ResolveUsageDateRange validates a preset range ("today", "7d", "30d",
// "month", "all") or explicit YYYY-MM-DD from/to UTC date bounds relative to
// nowUTC.
func ResolveUsageDateRange(rangeParam, fromParam, toParam string, nowUTC time.Time) (normRange, fromDay, toDay string, ok bool) {
	now := nowUTC.UTC()
	today := now.Format("2006-01-02")
	from := strings.TrimSpace(fromParam)
	to := strings.TrimSpace(toParam)
	if from != "" || to != "" {
		if from != "" {
			if _, err := time.Parse("2006-01-02", from); err != nil {
				return "", "", "", false
			}
		}
		if to != "" {
			if _, err := time.Parse("2006-01-02", to); err != nil {
				return "", "", "", false
			}
		}
		if from != "" && to != "" && from > to {
			return "", "", "", false
		}
		return "custom", from, to, true
	}

	r := strings.ToLower(strings.TrimSpace(rangeParam))
	if r == "" {
		r = "30d"
	}
	switch r {
	case "today":
		return "today", today, today, true
	case "7d":
		return "7d", now.AddDate(0, 0, -6).Format("2006-01-02"), today, true
	case "30d":
		return "30d", now.AddDate(0, 0, -29).Format("2006-01-02"), today, true
	case "month":
		first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
		return "month", first, today, true
	case "all":
		return "all", "", "", true
	default:
		return "", "", "", false
	}
}
