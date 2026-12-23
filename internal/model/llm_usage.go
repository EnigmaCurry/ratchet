package model

import (
	"fmt"
	"math/bits"
	"strconv"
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

	// Grant token budget periods (UTC calendar boundaries).
	BudgetPeriodDay   = "day"
	BudgetPeriodMonth = "month"

	// MaxGrantBudgetTokens bounds a grant's token_limit so arithmetic (including
	// threshold comparisons and period sums) never overflows int64.
	MaxGrantBudgetTokens int64 = 1_000_000_000_000_000

	// Owner threshold notice identifiers (recorded at most once per period).
	BudgetNoticeThresholdWarn80 = "warn80"
	BudgetNoticeThresholdLimit  = "limit"
)

// FormatTokenInt formats a non-negative token count with ASCII thousands
// separators (e.g. 1100 -> "1,100") for human-readable notices.
func FormatTokenInt(n int64) string {
	neg := n < 0
	var s string
	if neg {
		// Handle math.MinInt64 safely via uint64.
		s = strconv.FormatUint(uint64(-(n+1))+1, 10)
	} else {
		s = strconv.FormatInt(n, 10)
	}
	if len(s) <= 3 {
		if neg {
			return "-" + s
		}
		return s
	}
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
		if rem < len(s) {
			b.WriteByte(',')
		}
	}
	for i := rem; i < len(s); i += 3 {
		if i > rem {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

// ValidateGrantBudget validates and normalizes a (tokenLimit, budgetPeriod)
// pair. A limit of 0 removes the budget (unlimited) and normalizes period to "".
func ValidateGrantBudget(tokenLimit int64, budgetPeriod string) (int64, string, error) {
	if tokenLimit < 0 {
		return 0, "", fmt.Errorf("token_limit must be >= 0")
	}
	if tokenLimit > MaxGrantBudgetTokens {
		return 0, "", fmt.Errorf("token_limit exceeds maximum (%d)", MaxGrantBudgetTokens)
	}
	p := strings.ToLower(strings.TrimSpace(budgetPeriod))
	if p != "" && p != BudgetPeriodDay && p != BudgetPeriodMonth {
		return 0, "", fmt.Errorf("budget_period must be %q or %q", BudgetPeriodDay, BudgetPeriodMonth)
	}
	if tokenLimit == 0 {
		return 0, "", nil
	}
	if p == "" {
		return 0, "", fmt.Errorf("budget_period (%q or %q) is required when token_limit > 0", BudgetPeriodDay, BudgetPeriodMonth)
	}
	return tokenLimit, p, nil
}

func isASCIIUnsignedDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// ParseBudgetSpec parses a CLI/human budget specification such as "500k/day",
// "2m/month", "1.5m/month", "100000/day", or "0"/"unlimited"/"none" (to clear).
func ParseBudgetSpec(raw string) (int64, string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "", "0", "none", "unlimited", "off", "clear":
		return 0, "", nil
	}
	parts := strings.Split(s, "/")
	if len(parts) != 2 {
		return 0, "", fmt.Errorf("invalid budget %q: expected <tokens>/<day|month> (e.g. 500k/day, 2m/month) or unlimited", raw)
	}
	numStr := strings.TrimSpace(strings.ReplaceAll(parts[0], "_", ""))
	numStr = strings.ReplaceAll(numStr, ",", "")
	periodStr := strings.TrimSpace(parts[1])

	var period string
	switch periodStr {
	case "day", "d", "daily":
		period = BudgetPeriodDay
	case "month", "mo", "monthly":
		period = BudgetPeriodMonth
	default:
		return 0, "", fmt.Errorf("invalid budget period %q: expected day or month", parts[1])
	}
	if numStr == "" {
		return 0, "", fmt.Errorf("invalid budget %q: missing token limit", raw)
	}

	var mult int64 = 1
	last := numStr[len(numStr)-1]
	switch last {
	case 'k':
		mult = 1_000
		numStr = numStr[:len(numStr)-1]
	case 'm':
		mult = 1_000_000
		numStr = numStr[:len(numStr)-1]
	case 'b':
		mult = 1_000_000_000
		numStr = numStr[:len(numStr)-1]
	}
	if numStr == "" {
		return 0, "", fmt.Errorf("invalid budget %q: missing numeric value", raw)
	}

	var limit int64
	if strings.Contains(numStr, ".") {
		if mult == 1 {
			return 0, "", fmt.Errorf("invalid budget %q: fractional tokens require a suffix (k/m/b)", raw)
		}
		dotParts := strings.Split(numStr, ".")
		if len(dotParts) != 2 || !isASCIIUnsignedDigits(dotParts[0]) || !isASCIIUnsignedDigits(dotParts[1]) {
			return 0, "", fmt.Errorf("invalid budget %q: malformed number", raw)
		}
		whole, err := strconv.ParseInt(dotParts[0], 10, 64)
		if err != nil || whole < 0 {
			return 0, "", fmt.Errorf("invalid budget %q: malformed number", raw)
		}
		fracStr := dotParts[1]
		if len(fracStr) > 9 {
			return 0, "", fmt.Errorf("invalid budget %q: too many decimal places", raw)
		}
		fracVal, err := strconv.ParseInt(fracStr, 10, 64)
		if err != nil || fracVal < 0 {
			return 0, "", fmt.Errorf("invalid budget %q: malformed number", raw)
		}
		scale := int64(1)
		for i := 0; i < len(fracStr); i++ {
			scale *= 10
		}
		if mult%scale != 0 {
			return 0, "", fmt.Errorf("invalid budget %q: fractional precision exceeds suffix %c", raw, last)
		}
		if whole > MaxGrantBudgetTokens/mult {
			return 0, "", fmt.Errorf("token_limit exceeds maximum (%d)", MaxGrantBudgetTokens)
		}
		fracTokens := fracVal * (mult / scale)
		limit = whole*mult + fracTokens
	} else {
		if !isASCIIUnsignedDigits(numStr) {
			return 0, "", fmt.Errorf("invalid budget %q: malformed number", raw)
		}
		whole, err := strconv.ParseInt(numStr, 10, 64)
		if err != nil || whole < 0 {
			return 0, "", fmt.Errorf("invalid budget %q: malformed number", raw)
		}
		if whole > MaxGrantBudgetTokens/mult {
			return 0, "", fmt.Errorf("token_limit exceeds maximum (%d)", MaxGrantBudgetTokens)
		}
		limit = whole * mult
	}
	if limit <= 0 {
		return 0, "", fmt.Errorf("invalid budget %q: token limit must be > 0 (or use unlimited)", raw)
	}
	return ValidateGrantBudget(limit, period)
}

// BudgetPeriodWindow returns the canonical period key, inclusive UTC day
// bounds, and exact UTC reset timestamp for a grant budget period ("day" or
// "month") containing now.
func BudgetPeriodWindow(period string, now time.Time) (periodKey, fromDay, toDay string, resetAt time.Time, ok bool) {
	u := now.UTC()
	switch strings.ToLower(strings.TrimSpace(period)) {
	case BudgetPeriodDay:
		start := time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
		resetAt = start.AddDate(0, 0, 1)
		dayStr := start.Format("2006-01-02")
		return "day:" + dayStr, dayStr, dayStr, resetAt, true
	case BudgetPeriodMonth:
		start := time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC)
		resetAt = start.AddDate(0, 1, 0)
		fromDay = start.Format("2006-01-02")
		toDay = resetAt.AddDate(0, 0, -1).Format("2006-01-02")
		return "month:" + start.Format("2006-01"), fromDay, toDay, resetAt, true
	default:
		return "", "", "", time.Time{}, false
	}
}

// ReachedBudgetThresholdPct reports whether used/limit >= pct/100 using exact
// 128-bit integer arithmetic so large limits can never overflow int64.
func ReachedBudgetThresholdPct(used, limit int64, pct uint64) bool {
	if limit <= 0 || used <= 0 {
		return false
	}
	if pct == 0 {
		return true
	}
	lhi, llo := bits.Mul64(uint64(used), 100)
	rhi, rlo := bits.Mul64(uint64(limit), pct)
	if lhi != rhi {
		return lhi > rhi
	}
	return llo >= rlo
}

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
	LLMModelID       string    `json:"llm_model_id"`
	ModelLabel       string    `json:"model_label"`
	ModelWireID      string    `json:"model_wire_id,omitempty"`
	Shared           bool      `json:"shared,omitempty"`
	SharedBy         string    `json:"shared_by,omitempty"`
	Unavailable      bool      `json:"unavailable,omitempty"`
	Deleted          bool      `json:"deleted,omitempty"`
	TokenLimit       int64     `json:"token_limit,omitempty"`
	BudgetPeriod     string    `json:"budget_period,omitempty"`
	PeriodUsedTokens int64     `json:"period_used_tokens,omitempty"`
	PeriodResetAt    time.Time `json:"period_reset_at,omitempty"`
	LLMUsageTotals
}

// BotBudgetPause is a durable pause record persisted in bot_budget_pauses when
// a bot or task is refused due to an exhausted shared-model grant budget.
// ModelLabel is never persisted; it is resolved at read time for the viewer.
type BotBudgetPause struct {
	BotID        string    `json:"bot_id"`
	PodID        string    `json:"pod_id"`
	SpenderID    string    `json:"-"`
	LLMModelID   string    `json:"llm_model_id"`
	Purpose      string    `json:"purpose,omitempty"`      // "chat" | "vision"
	PauseReason  string    `json:"pause_reason,omitempty"` // "exhausted" | "in_flight"
	ModelLabel   string    `json:"model_label,omitempty"`
	BudgetPeriod string    `json:"budget_period"`
	TokenLimit   int64     `json:"token_limit"`
	TokensUsed   int64     `json:"tokens_used"`
	ResetAt      time.Time `json:"reset_at"`
	PausedAt     time.Time `json:"paused_at"`
}

// LLMBudgetNotice describes a once-per-period threshold alert (80% or 100%)
// delivered to the owner of a shared model. It intentionally carries zero bot
// or Pod identifiers.
type LLMBudgetNotice struct {
	OwnerUserID        string    `json:"-"`
	GranteeUserID      string    `json:"grantee_user_id"`
	GranteeUsername    string    `json:"grantee_username,omitempty"`
	GranteeDisplayName string    `json:"grantee_display_name,omitempty"`
	LLMModelID         string    `json:"llm_model_id"`
	ModelLabel         string    `json:"model_label,omitempty"`
	PeriodKey          string    `json:"period_key"`
	BudgetPeriod       string    `json:"budget_period"`
	Threshold          string    `json:"threshold"` // "warn80" | "limit"
	TokensUsed         int64     `json:"tokens_used"`
	TokenLimit         int64     `json:"token_limit"`
	ResetAt            time.Time `json:"reset_at,omitempty"`
	SentAt             time.Time `json:"sent_at"`
}

// OwnerSharedLLMUsageQuery filters grantee spend against models owned by
// OwnerUserID across llm_usage_daily and llm_usage_events.
type OwnerSharedLLMUsageQuery struct {
	OwnerUserID   string
	FromDay       string
	ToDay         string
	LLMModelID    string
	GranteeUserID string
}

// OwnerSharedLLMUsageRow is one store-level (model, grantee, purpose) aggregate
// for the model owner's shared-usage view. It intentionally excludes bot_id and
// task_id so grantee bot/Pod details can never leak to the owner.
type OwnerSharedLLMUsageRow struct {
	LLMModelID    string `json:"llm_model_id"`
	GranteeUserID string `json:"grantee_user_id"`
	Purpose       string `json:"purpose"`
	LLMUsageTotals
}

// OwnerSharedLLMUsageStoreReport is returned by Store.QueryOwnerSharedLLMUsage.
type OwnerSharedLLMUsageStoreReport struct {
	Totals    LLMUsageTotals           `json:"totals"`
	Rows      []OwnerSharedLLMUsageRow `json:"rows"`
	ByPurpose []LLMUsagePurposeRow     `json:"by_purpose"`
	ByDay     []LLMUsageDayRow         `json:"by_day"`
}

// OwnerSharedLLMGranteeView summarizes one grantee's usage of a shared model
// for the owner, split strictly by purpose (never bot names or task IDs).
type OwnerSharedLLMGranteeView struct {
	GranteeUserID      string               `json:"grantee_user_id"`
	GranteeUsername    string               `json:"grantee_username"`
	GranteeDisplayName string               `json:"grantee_display_name,omitempty"`
	GranteeDeleted     bool                 `json:"grantee_deleted,omitempty"`
	GrantActive        bool                 `json:"grant_active"`
	TokenLimit         int64                `json:"token_limit,omitempty"`
	BudgetPeriod       string               `json:"budget_period,omitempty"`
	PeriodUsedTokens   int64                `json:"period_used_tokens,omitempty"`
	PeriodResetAt      time.Time            `json:"period_reset_at,omitempty"`
	Totals             LLMUsageTotals       `json:"totals"`
	ByPurpose          []LLMUsagePurposeRow `json:"by_purpose"`
}

// OwnerSharedLLMModelView groups grantee usage under one owner-owned model.
type OwnerSharedLLMModelView struct {
	LLMModelID  string                      `json:"llm_model_id"`
	ModelLabel  string                      `json:"model_label"`
	ModelWireID string                      `json:"model_wire_id,omitempty"`
	Deleted     bool                        `json:"deleted,omitempty"`
	Totals      LLMUsageTotals              `json:"totals"`
	Grantees    []OwnerSharedLLMGranteeView `json:"grantees"`
}

// AccountSharedLLMUsageResponse is returned by GET /api/account/llm/shared-usage
// and `ratchet llm usage --shared --json`.
type AccountSharedLLMUsageResponse struct {
	Range     string                    `json:"range"`
	From      string                    `json:"from,omitempty"`
	To        string                    `json:"to,omitempty"`
	Totals    LLMUsageTotals            `json:"totals"`
	ByModel   []OwnerSharedLLMModelView `json:"by_model"`
	ByPurpose []LLMUsagePurposeRow      `json:"by_purpose"`
	ByDay     []LLMUsageDayRow          `json:"by_day"`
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
