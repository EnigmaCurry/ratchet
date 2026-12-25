package model

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Pod bash command approval gate modes.
const (
	BashApprovalModeOff   = "off"   // default: today's behaviour, no gating
	BashApprovalModeRules = "rules" // ordered ask/allow globs; opaque always asks; non-human unmatched asks
	BashApprovalModeAll   = "all"   // every bash/monitor command asks
)

// Supported rule actions for BashApprovalRule.
const (
	BashApprovalActionAsk   = "ask"
	BashApprovalActionAllow = "allow"
)

// Bounds and defaults enforced on PodBashApprovalPolicy.
const (
	DefaultBashApprovalTimeoutHours = 24
	MaxBashApprovalTimeoutHours     = 24 * 365 // 1 year cap (8760 hours)
	MaxBashApprovalRules            = 128
	MaxBashApprovalPatternRunes     = 512
	MaxBashApprovalCommentRunes     = 160
	MaxBashApprovalReasonRunes      = 500
)

// Approval row lifecycle states in the bash_approvals table.
const (
	BashApprovalStatusPending     = "pending"
	BashApprovalStatusApproved    = "approved"
	BashApprovalStatusRunning     = "running"
	BashApprovalStatusExecuted    = "executed"
	BashApprovalStatusDenied      = "denied"
	BashApprovalStatusExpired     = "expired"
	BashApprovalStatusCancelled   = "cancelled"
	BashApprovalStatusInterrupted = "interrupted"
)

// Tool names that pass through the bash approval gate.
const (
	BashApprovalToolBash        = "bash"
	BashApprovalToolMonitor     = "monitor"
	BashApprovalToolPodServices = "pod_services"
	BashApprovalToolWriteFile   = "write_file"
	BashApprovalToolEditFile    = "edit_file"
)

// IsFileWriteTool reports whether tool is judged by the file that it writes, not by a command.
func IsFileWriteTool(tool string) bool {
	return tool == BashApprovalToolWriteFile || tool == BashApprovalToolEditFile
}

// Sentinel errors returned by bash approval transitions.
var (
	ErrBashApprovalNotPending   = errors.New("bash approval is no longer pending")
	ErrBashApprovalExpired      = errors.New("bash approval has expired")
	ErrBashApprovalHashMismatch = errors.New("bash approval command hash mismatch")
	ErrBashApprovalNotApproved  = errors.New("bash approval is not in approved state")
	ErrBashApprovalAlreadyOpen  = errors.New("bot already has a pending bash approval")
)

// BashApprovalRule defines one ordered glob pattern in a Pod's bash approval policy.
type BashApprovalRule struct {
	Action  string `json:"action"`            // "ask" | "allow"
	Pattern string `json:"pattern"`           // glob matched against each parsed simple command
	Comment string `json:"comment,omitempty"` // optional human note
}

// PodBashApprovalPolicy configures a Pod's control-plane bash approval gate.
// A nil *PodBashApprovalPolicy normalizes to Off (default).
type PodBashApprovalPolicy struct {
	Mode         string             `json:"mode"`                    // "off" (default) | "rules" | "all"
	TimeoutHours *int               `json:"timeout_hours,omitempty"` // nil -> 24h default; 0 -> never expire
	Rules        []BashApprovalRule `json:"rules,omitempty"`         // ordered, first match wins (used in "rules" mode)
}

// EffectiveMode returns the normalized mode of p, defaulting to BashApprovalModeOff.
func (p PodBashApprovalPolicy) EffectiveMode() string {
	m := strings.ToLower(strings.TrimSpace(p.Mode))
	if m == "" {
		return BashApprovalModeOff
	}
	return m
}

// EffectiveTimeoutHours returns the approval expiry window in hours:
// 24 when omitted (nil), 0 when explicitly disabled (never expire), or the
// positive configured value.
func (p PodBashApprovalPolicy) EffectiveTimeoutHours() int {
	if p.TimeoutHours == nil {
		return DefaultBashApprovalTimeoutHours
	}
	if *p.TimeoutHours < 0 {
		return DefaultBashApprovalTimeoutHours
	}
	return *p.TimeoutHours
}

// NormalizeAndValidateBashApprovalPolicy validates and canonicalizes p.
// A nil pointer normalizes to Off mode.
func NormalizeAndValidateBashApprovalPolicy(p *PodBashApprovalPolicy) (PodBashApprovalPolicy, error) {
	if p == nil {
		return PodBashApprovalPolicy{Mode: BashApprovalModeOff}, nil
	}
	mode := strings.ToLower(strings.TrimSpace(p.Mode))
	if mode == "" {
		mode = BashApprovalModeOff
	}
	switch mode {
	case BashApprovalModeOff, BashApprovalModeRules, BashApprovalModeAll:
	default:
		return PodBashApprovalPolicy{}, fmt.Errorf("invalid bash approval mode %q: must be %q, %q, or %q",
			p.Mode, BashApprovalModeOff, BashApprovalModeRules, BashApprovalModeAll)
	}

	out := PodBashApprovalPolicy{Mode: mode}
	if p.TimeoutHours != nil {
		h := *p.TimeoutHours
		if h < 0 || h > MaxBashApprovalTimeoutHours {
			return PodBashApprovalPolicy{}, fmt.Errorf("invalid timeout_hours %d: must be between 0 and %d", h, MaxBashApprovalTimeoutHours)
		}
		out.TimeoutHours = &h
	}

	if len(p.Rules) > MaxBashApprovalRules {
		return PodBashApprovalPolicy{}, fmt.Errorf("too many bash approval rules (%d): maximum is %d", len(p.Rules), MaxBashApprovalRules)
	}
	if len(p.Rules) > 0 {
		out.Rules = make([]BashApprovalRule, 0, len(p.Rules))
		for i, r := range p.Rules {
			clean, err := NormalizeAndValidateBashApprovalRule(r)
			if err != nil {
				return PodBashApprovalPolicy{}, fmt.Errorf("rules[%d]: %w", i, err)
			}
			out.Rules = append(out.Rules, clean)
		}
	}
	return out, nil
}

// NormalizeAndValidateBashApprovalRule validates and canonicalizes one rule.
func NormalizeAndValidateBashApprovalRule(r BashApprovalRule) (BashApprovalRule, error) {
	action := strings.ToLower(strings.TrimSpace(r.Action))
	switch action {
	case BashApprovalActionAsk, BashApprovalActionAllow:
	default:
		return BashApprovalRule{}, fmt.Errorf("invalid action %q: must be %q or %q", r.Action, BashApprovalActionAsk, BashApprovalActionAllow)
	}

	if !utf8.ValidString(r.Pattern) {
		return BashApprovalRule{}, fmt.Errorf("pattern must be valid UTF-8")
	}
	pat := strings.TrimSpace(r.Pattern)
	if pat == "" {
		return BashApprovalRule{}, fmt.Errorf("pattern must not be empty")
	}
	if utf8.RuneCountInString(pat) > MaxBashApprovalPatternRunes {
		return BashApprovalRule{}, fmt.Errorf("pattern exceeds maximum length of %d characters", MaxBashApprovalPatternRunes)
	}
	for _, ch := range pat {
		if unicode.IsControl(ch) {
			return BashApprovalRule{}, fmt.Errorf("pattern must not contain control characters or newlines")
		}
	}

	comment, err := sanitizeApprovalText(r.Comment, MaxBashApprovalCommentRunes, "comment")
	if err != nil {
		return BashApprovalRule{}, err
	}

	return BashApprovalRule{
		Action:  action,
		Pattern: pat,
		Comment: comment,
	}, nil
}

// SanitizeBashApprovalReason normalizes an operator's optional deny reason.
func SanitizeBashApprovalReason(raw string) (string, error) {
	return sanitizeApprovalText(raw, MaxBashApprovalReasonRunes, "reason")
}

func sanitizeApprovalText(raw string, maxRunes int, field string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", fmt.Errorf("%s must be valid UTF-8", field)
	}
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	clean := strings.TrimSpace(b.String())
	if utf8.RuneCountInString(clean) > maxRunes {
		return "", fmt.Errorf("%s exceeds maximum length of %d characters", field, maxRunes)
	}
	return clean, nil
}

// EqualBashApprovalPolicy reports whether two PodBashApprovalPolicy pointers
// normalize to the same effective configuration.
func EqualBashApprovalPolicy(a, b *PodBashApprovalPolicy) bool {
	na, errA := NormalizeAndValidateBashApprovalPolicy(a)
	nb, errB := NormalizeAndValidateBashApprovalPolicy(b)
	if errA != nil || errB != nil {
		return reflect.DeepEqual(a, b)
	}
	if na.Mode != nb.Mode {
		return false
	}
	if na.EffectiveTimeoutHours() != nb.EffectiveTimeoutHours() {
		return false
	}
	return reflect.DeepEqual(na.Rules, nb.Rules)
}

// BashApprovalWakeSource captures what triggered the turn that invoked a gated command.
type BashApprovalWakeSource struct {
	EventType     string `json:"event_type"`                // e.g. "user_message", "timer_event", "webhook_event", "bot_message"
	Sender        string `json:"sender,omitempty"`          // username, bot name, webhook slug, etc.
	SenderPodSlug string `json:"sender_pod_slug,omitempty"` // sender pod slug when from a peer bot
	Origin        string `json:"origin,omitempty"`          // "" | "matrix"
	Hop           int    `json:"hop,omitempty"`
	MaxHops       int    `json:"max_hops,omitempty"`
	HumanStarted  bool   `json:"human_started"`
	Mixed         bool   `json:"mixed,omitempty"`
	Label         string `json:"label,omitempty"` // concise human-readable label shown on the card
}

// BashApprovalRequester preserves peer-bot task requester attribution across
// approval suspension and resume so task relay and hop limits stay intact.
type BashApprovalRequester struct {
	BotID   string `json:"bot_id,omitempty"`
	PodID   string `json:"pod_id,omitempty"`
	ChainID string `json:"chain_id,omitempty"`
	Hop     int    `json:"hop,omitempty"`
	TaskID  string `json:"task_id,omitempty"`
}

// BashApprovalReasonPart is a piece of the sentence that says why the gate asks.
type BashApprovalReasonPart struct {
	Text    string `json:"text"`
	Command bool   `json:"command,omitempty"` // comes from the command (or a rule), not from the gate
}

// BashApprovalPayload holds the sensitive execution and turn metadata for a
// pending approval. On encrypted Pods this JSON blob is sealed under the Pod's
// DEK (AAD scope "bash_approvals.payload").
type BashApprovalPayload struct {
	Tool                  string                   `json:"tool"` // BashApprovalTool*
	Command               string                   `json:"command"`
	Cwd                   string                   `json:"cwd"`
	WaitSeconds           int                      `json:"wait_seconds,omitempty"`
	Background            bool                     `json:"background,omitempty"`
	NotifyOnExit          bool                     `json:"notify_on_exit,omitempty"`
	Description           string                   `json:"description,omitempty"`             // monitor tool
	TimeoutSeconds        int                      `json:"timeout_seconds,omitempty"`         // monitor tool
	Persistent            bool                     `json:"persistent,omitempty"`              // monitor tool
	ServiceAction         string                   `json:"service_action,omitempty"`          // pod_services tool ("reload" | "start" | "restart")
	ServiceName           string                   `json:"service_name,omitempty"`            // pod_services tool
	ServiceConfigSHA256   string                   `json:"service_config_sha256,omitempty"`   // canonical SHA-256 of resolved /workspace/etc/services.toml target(s)
	ServiceConfigTOML     string                   `json:"service_config_toml,omitempty"`     // verified raw /workspace/etc/services.toml bytes (sealed under Pod DEK)
	ServiceConfigReadable bool                     `json:"service_config_readable,omitempty"` // true iff services.toml was readable & valid at gate time
	FilePath              string                   `json:"file_path,omitempty"`               // write_file and edit_file, as the bot gave it
	FileContent           string                   `json:"file_content,omitempty"`            // write_file
	FileAppend            bool                     `json:"file_append,omitempty"`             // write_file
	EditTarget            string                   `json:"edit_target,omitempty"`             // edit_file: the text that is replaced
	EditReplacement       string                   `json:"edit_replacement,omitempty"`        // edit_file
	Mode                  string                   `json:"mode"`                              // "rules" | "all"
	Reason                string                   `json:"reason,omitempty"`
	ReasonParts           []BashApprovalReasonPart `json:"reason_parts,omitempty"` // Reason, in pieces
	MatchedRuleIndex      int                      `json:"matched_rule_index"`     // -1 if none matched
	MatchedRulePattern    string                   `json:"matched_rule_pattern,omitempty"`
	Opaque                bool                     `json:"opaque,omitempty"`
	OpaqueReason          string                   `json:"opaque_reason,omitempty"`
	TriggerCommands       []string                 `json:"trigger_commands,omitempty"`
	SuggestedAllowPattern string                   `json:"suggested_allow_pattern,omitempty"`
	AllowPatternExactOnly bool                     `json:"allow_pattern_exact_only,omitempty"`
	CanAlwaysAllow        bool                     `json:"can_always_allow,omitempty"`
	WakeSource            BashApprovalWakeSource   `json:"wake_source"`
	ChainID               string                   `json:"chain_id,omitempty"`
	HopCount              int                      `json:"hop_count,omitempty"`
	Requester             *BashApprovalRequester   `json:"requester,omitempty"`
	DecisionReason        string                   `json:"decision_reason,omitempty"`
	AlwaysAllowPattern    string                   `json:"always_allow_pattern,omitempty"`
}

// BashApproval is the durable, single-use execution record in bash_approvals.
type BashApproval struct {
	ID            string              `json:"id"` // "apr-" + uuid
	PodID         string              `json:"pod_id"`
	BotID         string              `json:"bot_id"`
	ToolCallID    string              `json:"tool_call_id"`
	Status        string              `json:"status"` // BashApprovalStatus*
	CommandSHA256 string              `json:"command_sha256"`
	Payload       BashApprovalPayload `json:"payload"`
	DecidedBy     string              `json:"decided_by,omitempty"`
	DecidedAt     *time.Time          `json:"decided_at,omitempty"`
	ExpiresAt     *time.Time          `json:"expires_at,omitempty"` // nil = never expires
	CreatedAt     time.Time           `json:"created_at"`
}

// ApprovalCancelledByLock is the DecidedBy of an approved command that did not start before
// its Pod was locked. All that begin with ApprovalCancelledByLockPrefix mean so.
const (
	ApprovalCancelledByLockPrefix = "system:pod_"
	ApprovalCancelledByLock       = ApprovalCancelledByLockPrefix + "locked"
)

// BashApprovalRecord is what a decision on an approval leaves: rows for the bot's log, and
// the event that tells the bot. Messages with OfEvent set to the event's ID are its text.
type BashApprovalRecord struct {
	Messages []Message // the store fills in what it assigns, such as Seq
	Event    *MailboxEvent
}

// BashApprovalRecorder makes the record of an approval that has just been decided. The
// store writes it together with the decision, or neither. It runs inside a transaction, so
// it must not use the store. It may be nil, and may return nil.
type BashApprovalRecorder func(BashApproval) *BashApprovalRecord

// BashApprovalRef is a lock-safe lightweight pointer to a bash_approvals row
// containing zero sensitive command content.
type BashApprovalRef struct {
	ID        string     `json:"id"`
	PodID     string     `json:"pod_id"`
	BotID     string     `json:"bot_id"`
	Status    string     `json:"status"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
}

// BashApprovalPrompt is stored as JSON in a role="tool",
// event_type="bash_approval_prompt" message and returned in pending_approvals.
type BashApprovalPrompt struct {
	ID                    string                   `json:"id"`
	Tool                  string                   `json:"tool"`
	Command               string                   `json:"command"`
	Cwd                   string                   `json:"cwd"`
	Background            bool                     `json:"background,omitempty"`
	WaitSeconds           int                      `json:"wait_seconds,omitempty"`
	NotifyOnExit          bool                     `json:"notify_on_exit,omitempty"`
	Description           string                   `json:"description,omitempty"`
	TimeoutSeconds        int                      `json:"timeout_seconds,omitempty"`
	Persistent            bool                     `json:"persistent,omitempty"`
	ServiceAction         string                   `json:"service_action,omitempty"`
	ServiceName           string                   `json:"service_name,omitempty"`
	FilePath              string                   `json:"file_path,omitempty"` // write_file and edit_file: the file that is written
	FileAppend            bool                     `json:"file_append,omitempty"`
	FileTexts             []BashApprovalFileText   `json:"file_texts,omitempty"`
	CommandSHA256         string                   `json:"command_sha256"`
	Mode                  string                   `json:"mode"`
	Reason                string                   `json:"reason,omitempty"`
	ReasonParts           []BashApprovalReasonPart `json:"reason_parts,omitempty"` // Reason, in pieces
	MatchedRuleIndex      int                      `json:"matched_rule_index"`
	MatchedRulePattern    string                   `json:"matched_rule_pattern,omitempty"`
	Opaque                bool                     `json:"opaque,omitempty"`
	OpaqueReason          string                   `json:"opaque_reason,omitempty"`
	TriggerCommands       []string                 `json:"trigger_commands,omitempty"`
	SuggestedAllowPattern string                   `json:"suggested_allow_pattern,omitempty"`
	AllowPatternExactOnly bool                     `json:"allow_pattern_exact_only,omitempty"`
	CanAlwaysAllow        bool                     `json:"can_always_allow,omitempty"`
	WakeSource            BashApprovalWakeSource   `json:"wake_source"`
	ExpiresAt             *time.Time               `json:"expires_at,omitempty"`
	CreatedAt             time.Time                `json:"created_at"`
}

// MaxBashApprovalFileTextRunes bounds what the card shows of each text of a file write.
const MaxBashApprovalFileTextRunes = 8000

// BashApprovalFileText is a text of write_file or edit_file as the card shows it.
type BashApprovalFileText struct {
	Kind  string `json:"kind"`            // "content" | "old" | "new"
	Text  string `json:"text"`            // the start of it, up to MaxBashApprovalFileTextRunes
	Chars int    `json:"chars"`           // of the whole text
	Cut   int    `json:"cut,omitempty"`   // characters that Text leaves out at the end
	Lines int    `json:"lines,omitempty"` // of the whole text

	CutHidden bool `json:"cut_hidden,omitempty"` // hidden characters are among those left out
}

func newFileText(kind, s string) BashApprovalFileText {
	t := BashApprovalFileText{Kind: kind, Text: s, Chars: utf8.RuneCountInString(s)}
	if s != "" {
		t.Lines = strings.Count(strings.TrimSuffix(s, "\n"), "\n") + 1
	}
	if t.Cut = max(t.Chars-MaxBashApprovalFileTextRunes, 0); t.Cut > 0 {
		runes := []rune(s)
		t.Text = string(runes[:MaxBashApprovalFileTextRunes])
		t.CutHidden = slices.ContainsFunc(runes[MaxBashApprovalFileTextRunes:], hiddenChar)
	}
	return t
}

// hiddenChar is HIDDEN_CHAR of web/bash-approval.js: characters that show nothing, look like
// a plain space or change the order of the text. A byte that is not UTF-8 counts too. The two
// need not agree on every character: Go's Unicode tables are older than those of a browser,
// so characters that are new in Unicode (about 10,600) count as unassigned, thus hidden, only
// here. The card then warns once too often, which is the safe side.
func hiddenChar(r rune) bool {
	switch {
	case r == '\n' || r == '\t' || r == ' ':
		return false
	case r == utf8.RuneError || r == 0x2800:
		return true
	}
	return unicode.In(r, unicode.C, unicode.Z, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
}

func fileTexts(p BashApprovalPayload) []BashApprovalFileText {
	switch p.Tool {
	case BashApprovalToolWriteFile:
		return []BashApprovalFileText{newFileText("content", p.FileContent)}
	case BashApprovalToolEditFile:
		return []BashApprovalFileText{newFileText("old", p.EditTarget), newFileText("new", p.EditReplacement)}
	}
	return nil
}

// cleanFilePath is the path as the sandbox reads it.
func cleanFilePath(p string) string {
	if strings.HasPrefix(p, "/") {
		return path.Clean(p)
	}
	return p
}

// ToPrompt projects a BashApproval row into the UI-facing BashApprovalPrompt.
func (a BashApproval) ToPrompt() BashApprovalPrompt {
	return BashApprovalPrompt{
		ID:                    a.ID,
		Tool:                  a.Payload.Tool,
		Command:               a.Payload.Command,
		Cwd:                   a.Payload.Cwd,
		Background:            a.Payload.Background,
		WaitSeconds:           a.Payload.WaitSeconds,
		NotifyOnExit:          a.Payload.NotifyOnExit,
		Description:           a.Payload.Description,
		TimeoutSeconds:        a.Payload.TimeoutSeconds,
		Persistent:            a.Payload.Persistent,
		ServiceAction:         a.Payload.ServiceAction,
		ServiceName:           a.Payload.ServiceName,
		FilePath:              cleanFilePath(a.Payload.FilePath),
		FileAppend:            a.Payload.FileAppend,
		FileTexts:             fileTexts(a.Payload),
		CommandSHA256:         a.CommandSHA256,
		Mode:                  a.Payload.Mode,
		Reason:                a.Payload.Reason,
		ReasonParts:           append([]BashApprovalReasonPart(nil), a.Payload.ReasonParts...),
		MatchedRuleIndex:      a.Payload.MatchedRuleIndex,
		MatchedRulePattern:    a.Payload.MatchedRulePattern,
		Opaque:                a.Payload.Opaque,
		OpaqueReason:          a.Payload.OpaqueReason,
		TriggerCommands:       append([]string(nil), a.Payload.TriggerCommands...),
		SuggestedAllowPattern: a.Payload.SuggestedAllowPattern,
		AllowPatternExactOnly: a.Payload.AllowPatternExactOnly,
		CanAlwaysAllow:        a.Payload.CanAlwaysAllow,
		WakeSource:            a.Payload.WakeSource,
		ExpiresAt:             a.ExpiresAt,
		CreatedAt:             a.CreatedAt,
	}
}

// BashApprovalVerdictFailed is the verdict of a second decision message, behind that of the
// approval: the approved file write failed. It is no status of the approval, which is
// executed.
const BashApprovalVerdictFailed = "failed"

// BashApprovalVerdictStopped is likewise that of an approved file write that was stopped, for
// example by the user, before it was known how it went. Reason says what is known of the file.
const BashApprovalVerdictStopped = "stopped"

// BashApprovalDecision is stored as JSON in a role="system",
// event_type="bash_approval_decision" message to record every approval decision
// in the bot's durable timeline.
type BashApprovalDecision struct {
	ApprovalID         string    `json:"approval_id"`
	Tool               string    `json:"tool"`
	Command            string    `json:"command"`
	Cwd                string    `json:"cwd"`
	Background         bool      `json:"background,omitempty"`
	Verdict            string    `json:"verdict"` // "approved" | "denied" | "expired" | "cancelled" | "failed" | "stopped"
	Who                string    `json:"who"`
	When               time.Time `json:"when"`
	Reason             string    `json:"reason,omitempty"`
	AlwaysAllowPattern string    `json:"always_allow_pattern,omitempty"`
}

// BashApprovalActionRequest is posted to POST /api/bots/{botID}/approvals/{approvalID}.
type BashApprovalActionRequest struct {
	Decision           string `json:"decision"`                       // "approve" | "deny"
	Reason             string `json:"reason,omitempty"`               // optional deny reason
	AlwaysAllow        bool   `json:"always_allow,omitempty"`         // owner-only: insert allow rule
	AlwaysAllowPattern string `json:"always_allow_pattern,omitempty"` // edited or server-suggested pattern
	CommandSHA256      string `json:"command_sha256,omitempty"`       // optional integrity echo
}

// BashApprovalActionResponse is returned by POST /api/bots/{botID}/approvals/{approvalID}.
type BashApprovalActionResponse struct {
	ApprovalID         string                 `json:"approval_id"`
	Status             string                 `json:"status"`
	Policy             *PodBashApprovalPolicy `json:"policy,omitempty"`
	AlwaysAllowPattern string                 `json:"always_allow_pattern,omitempty"`
}

// UpdatePodBashApprovalPolicyResponse is returned by PUT /api/pods/{podID}/bash-approval-policy.
type UpdatePodBashApprovalPolicyResponse struct {
	BashApprovalPolicy PodBashApprovalPolicy `json:"bash_approval_policy"`
}

// TestBashApprovalPolicyRequest is posted to POST /api/pods/{podID}/bash-approval-policy/test.
type TestBashApprovalPolicyRequest struct {
	Command      string                 `json:"command"`
	Tool         string                 `json:"tool,omitempty"` // "" or "bash": Command; "write_file" | "edit_file": Path
	Path         string                 `json:"path,omitempty"`
	Policy       *PodBashApprovalPolicy `json:"policy,omitempty"` // optional unsaved draft; nil uses Pod's saved policy
	HumanStarted *bool                  `json:"human_started,omitempty"`
}

// ComputeBashApprovalHash returns the canonical SHA-256 hex digest binding a
// BashApproval's exact execution parameters (pod, bot, tool, command, cwd,
// background, wait_seconds, notify_on_exit, monitor options, and the path and
// texts of a file write).
func ComputeBashApprovalHash(podID, botID string, p BashApprovalPayload) string {
	tool := strings.TrimSpace(p.Tool)
	if tool == "" {
		tool = BashApprovalToolBash
	}
	canon := struct {
		PodID                 string `json:"pod_id"`
		BotID                 string `json:"bot_id"`
		Tool                  string `json:"tool"`
		Command               string `json:"command"`
		Cwd                   string `json:"cwd"`
		WaitSeconds           int    `json:"wait_seconds"`
		Background            bool   `json:"background"`
		NotifyOnExit          bool   `json:"notify_on_exit"`
		Description           string `json:"description"`
		TimeoutSeconds        int    `json:"timeout_seconds"`
		Persistent            bool   `json:"persistent"`
		ServiceAction         string `json:"service_action"`
		ServiceName           string `json:"service_name"`
		ServiceConfigSHA256   string `json:"service_config_sha256,omitempty"`
		ServiceConfigReadable bool   `json:"service_config_readable,omitempty"`
		FilePath              string `json:"file_path,omitempty"`
		FileContent           string `json:"file_content,omitempty"`
		FileAppend            bool   `json:"file_append,omitempty"`
		EditTarget            string `json:"edit_target,omitempty"`
		EditReplacement       string `json:"edit_replacement,omitempty"`
	}{
		PodID:                 podID,
		BotID:                 botID,
		Tool:                  tool,
		Command:               p.Command,
		Cwd:                   p.Cwd,
		WaitSeconds:           p.WaitSeconds,
		Background:            p.Background,
		NotifyOnExit:          p.NotifyOnExit,
		Description:           p.Description,
		TimeoutSeconds:        p.TimeoutSeconds,
		Persistent:            p.Persistent,
		ServiceAction:         p.ServiceAction,
		ServiceName:           p.ServiceName,
		ServiceConfigSHA256:   p.ServiceConfigSHA256,
		ServiceConfigReadable: p.ServiceConfigReadable,
		FilePath:              p.FilePath,
		FileContent:           p.FileContent,
		FileAppend:            p.FileAppend,
		EditTarget:            p.EditTarget,
		EditReplacement:       p.EditReplacement,
	}
	b, _ := json.Marshal(canon)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// BashApprovalStore is the optional store interface implemented by SQLiteStore
// for Pod bash approval policy updates and durable bash_approvals persistence.
type BashApprovalStore interface {
	UpdatePodBashApprovalPolicy(ctx context.Context, podID string, policy *PodBashApprovalPolicy) (Pod, error)
	// EditPodBashApprovalPolicy changes the stored policy with edit. When the
	// policy changes in between, edit runs again on the new one.
	EditPodBashApprovalPolicy(ctx context.Context, podID string, edit func(current *PodBashApprovalPolicy) (PodBashApprovalPolicy, error)) (Pod, error)
	CreateBashApproval(ctx context.Context, apr BashApproval) (BashApproval, error)
	GetBashApproval(ctx context.Context, id string) (BashApproval, error)
	ListPendingBashApprovalsByBot(ctx context.Context, botID string) ([]BashApproval, error)
	ListApprovedBashApprovalsByPod(ctx context.Context, podID string) ([]BashApproval, error)
	HasPendingBashApproval(ctx context.Context, botID string, now time.Time) (bool, error)
	CountPendingBashApprovalsByPod(ctx context.Context, podID string, now time.Time) (int, error)
	CountPendingBashApprovalsByPodMap(ctx context.Context, now time.Time) (map[string]int, error)
	ApproveBashApproval(ctx context.Context, id, botID, decidedBy, expectedHash, alwaysAllowPattern string, now time.Time, record BashApprovalRecorder) (BashApproval, error)
	DenyBashApproval(ctx context.Context, id, botID, decidedBy, reason string, now time.Time, record BashApprovalRecorder) (BashApproval, error)
	ClaimApprovedBashApprovalForRun(ctx context.Context, id, botID string) (BashApproval, error)
	MarkBashApprovalExecuted(ctx context.Context, id string) error
	// MarkBashApprovalInterrupted fails with ErrBashApprovalNotApproved if it is not running.
	MarkBashApprovalInterrupted(ctx context.Context, id string, record BashApprovalRecorder) error
	// CancelUnstartedBashApproval ends an approved command that will not run. The recorded
	// event is ev, which is stored already, with the payload it gets. The approval that
	// record gets has only an ID if it cannot be read. Fails with
	// ErrBashApprovalNotApproved if it is neither approved nor cancelled.
	CancelUnstartedBashApproval(ctx context.Context, id string, ev MailboxEvent, cancelledBy string, now time.Time, record BashApprovalRecorder) error
	ExpireBashApproval(ctx context.Context, id string, now time.Time, record BashApprovalRecorder) (BashApproval, bool, error)
	ListExpiredPendingBashApprovalRefs(ctx context.Context, podID string, now time.Time) ([]BashApprovalRef, error)
	ListRunningBashApprovalRefs(ctx context.Context, podID string) ([]BashApprovalRef, error)
	CancelPendingBashApprovalsByBot(ctx context.Context, botID, cancelledBy string, now time.Time) (int, error)
	CancelPendingBashApprovalsForExactBot(ctx context.Context, botID, cancelledBy string, now time.Time) (int, error)
	CancelApprovedBashApprovalsByPod(ctx context.Context, podID, cancelledBy string, now time.Time) (int, error)
}
