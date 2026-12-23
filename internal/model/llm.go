package model

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// LLMResolver resolves the runtime LLM endpoint and model target for a bot and
// purpose ("chat" or "vision"). *llm.Router implements both LLMClient and
// LLMResolver.
type LLMResolver interface {
	ResolveBotModel(ctx context.Context, pod Pod, bot Bot, purpose string) (*LLMTarget, error)
}

// Supported LLM endpoint wire protocol types.
const (
	LLMAPITypeOpenAIChat = "openai_chat"
)

// Persisted test statuses for endpoints and models.
const (
	LLMTestStatusOK      = "ok"
	LLMTestStatusPartial = "partial"
	LLMTestStatusError   = "error"
)

var (
	// ErrNoLLMConfigured indicates no usable LLM model is configured for the
	// account (and no fallback is available).
	ErrNoLLMConfigured = errors.New("no working LLM model configured")

	// ErrBotModelUnavailable indicates a bot explicitly selected an LLM model
	// that no longer exists, is disabled, has a disabled endpoint, or is not
	// usable by the owning user. Callers must fail closed rather than silently
	// falling back to another model.
	ErrBotModelUnavailable = errors.New("bot's selected LLM model is unavailable")

	// ErrGrantBudgetExceeded indicates a granted LLM model's usage budget has
	// been exhausted (reserved seam for usage-ledger stage 2). Task model
	// fallback MUST NOT treat this as ErrBotModelUnavailable.
	ErrGrantBudgetExceeded = errors.New("shared LLM model budget exhausted")
)

const (
	// Budget pause reasons distinguish settled exhaustion from temporary
	// reservation wait timeouts / waiter-cap refusals while other calls run.
	BudgetPauseReasonExhausted = "exhausted"
	BudgetPauseReasonInFlight  = "in_flight"
)

// GrantBudgetExceededError wraps ErrGrantBudgetExceeded with model context.
// It intentionally does NOT match ErrBotModelUnavailable or ErrNoLLMConfigured
// so task fallback never silently switches models on budget exhaustion.
type GrantBudgetExceededError struct {
	BotID         string
	ModelRowID    string
	ModelLabel    string
	BudgetPeriod  string // "day" | "month"
	TokenLimit    int64
	TokensUsed    int64
	ResetAt       time.Time
	PauseReason   string // BudgetPauseReasonExhausted | BudgetPauseReasonInFlight
	ReserveNeeded int64  // estimated prompt + max_tokens required by the refused call (internal only)
	Reason        string
}

func (e *GrantBudgetExceededError) Error() string {
	label := e.ModelLabel
	if label == "" {
		label = e.ModelRowID
	}
	if label == "" {
		label = "shared model"
	}
	prefix := "budget exhausted for "
	if e.PauseReason == BudgetPauseReasonInFlight {
		prefix = "budget headroom held by in-flight calls for "
	}
	if e.Reason != "" {
		return fmt.Sprintf("%s%s: %s", prefix, label, e.Reason)
	}
	return prefix + label
}

func (e *GrantBudgetExceededError) Is(target error) bool {
	return target == ErrGrantBudgetExceeded
}

// TaskFallbackCause values distinguish why a task fell back to its parent's
// model (used to emit at most one notice per task per cause).
const (
	TaskFallbackCauseUnavailable        = "unavailable"
	TaskFallbackCauseDisabled           = "disabled"
	TaskFallbackCauseEndpointDisabled   = "endpoint_disabled"
	TaskFallbackCauseNoTools            = "no_tools"
	TaskFallbackCauseHoldsParentContext = "holds_parent_context"
)

// TaskModelFallback describes a runtime fallback from a task's chosen model
// (own override or parent's task default) to the parent bot's model.
type TaskModelFallback struct {
	ModelRowID string
	ModelLabel string
	Cause      string // TaskFallbackCause*
	Reason     string
	Source     string // "task" | "parent_task_default"
}

// NoticedKey returns the canonical dedup key ("<model_row_id>:<cause>") stored
// on the task row so each cause is announced once and re-announces after recovery.
func (f *TaskModelFallback) NoticedKey() string {
	if f == nil {
		return ""
	}
	return f.ModelRowID + ":" + f.Cause
}

// BotModelUnavailableError wraps ErrBotModelUnavailable with human-readable
// context naming the unavailable model and why it could not be used.
// When IsAccountDefault is true, it also matches ErrNoLLMConfigured.
type BotModelUnavailableError struct {
	BotID            string
	ModelRowID       string
	ModelLabel       string
	Purpose          string // "chat" | "vision"
	Cause            string // optional TaskFallbackCause*
	Reason           string
	IsAccountDefault bool
}

func (e *BotModelUnavailableError) Error() string {
	if e.IsAccountDefault {
		label := e.ModelLabel
		if label == "" {
			label = "Account Default"
		}
		if e.Reason != "" {
			return fmt.Sprintf("account default LLM model (%s) is unavailable: %s", label, e.Reason)
		}
		return fmt.Sprintf("account default LLM model (%s) is unavailable", label)
	}
	label := e.ModelLabel
	if label == "" {
		label = e.ModelRowID
	}
	if label == "" {
		label = "selected model"
	}
	kind := "selected model"
	if e.Purpose == "vision" {
		kind = "selected vision model"
	}
	if e.Reason != "" {
		return fmt.Sprintf("bot's %s (%s) is unavailable: %s", kind, label, e.Reason)
	}
	return fmt.Sprintf("bot's %s (%s) is unavailable", kind, label)
}

func (e *BotModelUnavailableError) Is(target error) bool {
	if target == ErrBotModelUnavailable {
		return true
	}
	if e.IsAccountDefault && target == ErrNoLLMConfigured {
		return true
	}
	return false
}

// LLMEndpoint is a user-owned LLM provider endpoint. APIKeyEnc and HeadersEnc
// hold AES-256-GCM ciphertexts and are never serialized to JSON.
type LLMEndpoint struct {
	ID             string    `json:"id"`
	OwnerUserID    string    `json:"owner_user_id"`
	Name           string    `json:"name"`
	APIType        string    `json:"api_type"`
	BaseURL        string    `json:"base_url"`
	APIKeyEnc      string    `json:"-"`
	APIKeyHint     string    `json:"api_key_hint"`
	HasAPIKey      bool      `json:"has_api_key"`
	HeadersEnc     string    `json:"-"`
	HeaderNames    []string  `json:"header_names"`
	MaxConcurrent  int       `json:"max_concurrent"` // 0 = auto (1 private/local, 4 public HTTPS)
	Enabled        bool      `json:"enabled"`
	LastTestStatus string    `json:"last_test_status"` // "" | "ok" | "error"
	LastTestError  string    `json:"last_test_error"`
	LastTestAt     time.Time `json:"last_test_at,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// LLMModel is a named model served by an LLMEndpoint.
type LLMModel struct {
	ID                     string    `json:"id"`
	EndpointID             string    `json:"endpoint_id"`
	OwnerUserID            string    `json:"owner_user_id"`
	ModelID                string    `json:"model_id"`
	DisplayName            string    `json:"display_name"`
	ContextWindow          int       `json:"context_window"` // 0 = server default
	MaxTokens              int       `json:"max_tokens"`     // 0 = server default (16384)
	SupportsTools          bool      `json:"supports_tools"`
	SupportsVision         bool      `json:"supports_vision"`
	DefaultReasoningEffort string    `json:"default_reasoning_effort"`
	Enabled                bool      `json:"enabled"`
	LastTestStatus         string    `json:"last_test_status"` // "" | "ok" | "partial" | "error"
	LastTestJSON           string    `json:"last_test_json,omitempty"`
	LastTestAt             time.Time `json:"last_test_at,omitempty"`
	CreatedAt              time.Time `json:"created_at"`
	UpdatedAt              time.Time `json:"updated_at"`
	// EndpointGroup is a response-scoped opaque equivalence token populated by
	// GET /api/account/llm so clients can compare whether own and granted
	// models share an endpoint without exposing endpoint_id or base_url.
	EndpointGroup string `json:"endpoint_group,omitempty"`
}

// GrantedLLMModelView is the minimal read-only projection of a model shared
// with a grantee via user_llm_grants. It intentionally omits owner_user_id,
// endpoint_id, base URL, API key metadata, and probe/test diagnostics, exposing
// only display metadata and the sharing admin's display/username label.
type GrantedLLMModelView struct {
	ID                     string    `json:"id"`
	ModelID                string    `json:"model_id"`
	DisplayName            string    `json:"display_name"`
	SharedBy               string    `json:"shared_by,omitempty"`
	EndpointGroup          string    `json:"endpoint_group,omitempty"`
	ContextWindow          int       `json:"context_window"`
	MaxTokens              int       `json:"max_tokens"`
	SupportsTools          bool      `json:"supports_tools"`
	SupportsVision         bool      `json:"supports_vision"`
	DefaultReasoningEffort string    `json:"default_reasoning_effort"`
	Enabled                bool      `json:"enabled"`
	TokenLimit             int64     `json:"token_limit,omitempty"`
	BudgetPeriod           string    `json:"budget_period,omitempty"`
	PeriodUsedTokens       int64     `json:"period_used_tokens,omitempty"`
	PeriodResetAt          time.Time `json:"period_reset_at,omitempty"`
}

// LLMModelGrantInfo is returned to a model's owning admin when listing who
// holds grants on that model (including a lightweight count of bots under each
// grantee currently referencing or defaulting to the shared model).
type LLMModelGrantInfo struct {
	ID                 string    `json:"id"`
	LLMModelID         string    `json:"llm_model_id"`
	GranteeUserID      string    `json:"grantee_user_id"`
	GranteeUsername    string    `json:"grantee_username"`
	GranteeDisplayName string    `json:"grantee_display_name"`
	GranteeDisabled    bool      `json:"grantee_disabled"`
	BotCount           int       `json:"bot_count"`
	TokenLimit         int64     `json:"token_limit,omitempty"`
	BudgetPeriod       string    `json:"budget_period,omitempty"`
	PeriodUsedTokens   int64     `json:"period_used_tokens,omitempty"`
	PeriodResetAt      time.Time `json:"period_reset_at,omitempty"`
	CreatedAt          time.Time `json:"created_at"`
}

// AdminGrantorGrantInfo describes a grant created by a user (active or dormant
// when the grantor was demoted/disabled or the model/endpoint was disabled),
// returned to administrators so grants are never orphaned. It intentionally
// omits endpoint URLs, headers, and API key metadata.
type AdminGrantorGrantInfo struct {
	ID                 string    `json:"id"`
	LLMModelID         string    `json:"llm_model_id"`
	ModelDisplayName   string    `json:"model_display_name"`
	WireModelID        string    `json:"wire_model_id"`
	GranteeUserID      string    `json:"grantee_user_id"`
	GranteeUsername    string    `json:"grantee_username"`
	GranteeDisplayName string    `json:"grantee_display_name"`
	GranteeDisabled    bool      `json:"grantee_disabled"`
	Enabled            bool      `json:"enabled"`
	Dormant            bool      `json:"dormant"`
	TokenLimit         int64     `json:"token_limit,omitempty"`
	BudgetPeriod       string    `json:"budget_period,omitempty"`
	CreatedAt          time.Time `json:"created_at"`
}

// AccessibleLLMModel pairs an LLMModel with its parent LLMEndpoint and
// ownership/sharing metadata for the single "models this user may use" seam.
type AccessibleLLMModel struct {
	Model              LLMModel
	Endpoint           LLMEndpoint
	Granted            bool
	GrantorUserID      string
	GrantorUsername    string
	GrantorDisplayName string
	TokenLimit         int64
	BudgetPeriod       string
}

// UserLLMGrant records an admin granting a user access to one of the admin's
// LLM models, with an optional per-period token budget.
type UserLLMGrant struct {
	ID            string    `json:"id"`
	GranteeUserID string    `json:"grantee_user_id"`
	GrantorUserID string    `json:"grantor_user_id"`
	LLMModelID    string    `json:"llm_model_id"`
	TokenLimit    int64     `json:"token_limit,omitempty"`
	BudgetPeriod  string    `json:"budget_period,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

// LLMBotReference identifies a bot that explicitly references an LLM model or
// endpoint (used for delete confirmation warnings).
type LLMBotReference struct {
	BotID          string `json:"bot_id"`
	BotName        string `json:"bot_name"`
	BotDisplayName string `json:"bot_display_name"`
	PodID          string `json:"pod_id"`
	PodSlug        string `json:"pod_slug"`
	PodDisplayName string `json:"pod_display_name"`
	UsesChat       bool   `json:"uses_chat"`
	UsesVision     bool   `json:"uses_vision"`
	UsesTasks      bool   `json:"uses_tasks"`
}

// LLMTarget is a fully resolved runtime dispatch target for llm.Router.
// Secrets live only in memory for the duration of the call and are never
// serialized to JSON.
type LLMTarget struct {
	EndpointID             string             `json:"-"`
	EndpointName           string             `json:"-"`
	OwnerUserID            string             `json:"-"`
	CallerUserID           string             `json:"-"`
	APIType                string             `json:"-"`
	BaseURL                string             `json:"-"`
	APIKey                 string             `json:"-"`
	Headers                map[string]string  `json:"-"`
	MaxConcurrent          int                `json:"-"`
	AllowPrivateURLs       bool               `json:"-"`
	ModelRowID             string             `json:"-"`
	ModelID                string             `json:"-"`
	DisplayName            string             `json:"-"`
	ContextWindow          int                `json:"-"`
	MaxTokens              int                `json:"-"`
	MaxTokensCeiling       int                `json:"-"` // non-zero when the model configured an explicit max_tokens ceiling
	SupportsTools          bool               `json:"-"`
	SupportsVision         bool               `json:"-"`
	DefaultReasoningEffort string             `json:"-"`
	Granted                bool               `json:"-"`
	GrantTokenLimit        int64              `json:"-"`
	GrantBudgetPeriod      string             `json:"-"`
	IsEnvFallback          bool               `json:"-"`
	IsTaskOverride         bool               `json:"-"`
	RequireTools           bool               `json:"-"`
	TaskFallback           *TaskModelFallback `json:"-"`
}

// EffectiveName returns the best human-readable label for this target's model.
func (t *LLMTarget) EffectiveName() string {
	if t == nil {
		return ""
	}
	if t.DisplayName != "" {
		return t.DisplayName
	}
	return t.ModelID
}
