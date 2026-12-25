package bashgate

import (
	"context"
	"github.com/EnigmaCurry/ratchet/internal/bashgate/cardtext"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// Action is the outcome of evaluating a bash or monitor command against a
// Pod's approval gate.
type Action string

const (
	ActionAllow Action = "allow"
	ActionAsk   Action = "ask"
)

// SimpleCommand is one extracted simple command from a parsed bash script.
type SimpleCommand struct {
	Argv           []string       `json:"argv"`
	Tilde          []bool         `json:"-"`                          // argv[i] starts with an unquoted ~, which bash replaces with HOME
	Raw            string         `json:"raw"`                        // space-joined normalized command using argv[0]
	Quoted         string         `json:"quoted"`                     // the words of argv with quotes where they need them, for showing; see quotedWords
	Typed          string         `json:"typed,omitempty"`            // the text of the command with its assignments and redirections, for showing; see typedText
	Basename       string         `json:"basename,omitempty"`         // space-joined normalized command using filepath.Base(argv[0]) when different
	Program        string         `json:"program"`                    // filepath.Base(argv[0])
	HasDynamicArgs bool           `json:"has_dynamic_args,omitempty"` // true if any arg[1:] had parameter/brace/command-subst expansion
	CanonicalForms []string       `json:"-"`                          // extra static forms (e.g. global-flag-stripped git/kubectl/terraform/doctl)
	shape          commandShape   // assignments and redirections around the words, for allow rules
	askTemplates   [][]TmplAtom   // other spellings, for ask rules only
	leadingGlob    string         // the first word that starts with a wildcard, when nothing else is dynamic
	dotSlash       *SimpleCommand // the command with ./ before such words
	real           *SimpleCommand // what this comes down to: `grm x` is `rm x`, for ask rules
	writes         cardtext.Text  // how it can write files or start a program, so that only an exact rule covers it; see asksAlone
	Templates      [][]TmplAtom   `json:"-"` // wildcard templates used for conservative ask-rule intersection when HasDynamicArgs is true
}

// ParsedCommand is the structured result of parsing a bash command string with
// mvdan.cc/sh/v3/syntax.
type ParsedCommand struct {
	Raw          string          `json:"raw"`
	Commands     []SimpleCommand `json:"commands,omitempty"`
	Opaque       bool            `json:"opaque,omitempty"`
	OpaqueReason string          `json:"opaque_reason,omitempty"`
	why          cardtext.Text   // OpaqueReason
	single       bool            // one command and nothing else
}

// EvalRequest is passed to a Judge to decide whether a command, or a write of
// write_file or edit_file, may execute immediately or must suspend for operator approval.
type EvalRequest struct {
	Command      string
	Path         string // the file of write_file and edit_file, for which Command does not count
	Cwd          string
	Tool         string // "bash" | "monitor" | "write_file" | "edit_file"
	Background   bool
	HumanStarted bool
	Policy       model.PodBashApprovalPolicy
	PodEnv       map[string]string // the Env of the Pod and of the bot, as the command gets them:
	BotEnv       map[string]string // they can change PATH and HOME
	Parsed       *ParsedCommand    // optional pre-parsed command; ParseCommand is called if nil
}

// CommandEvaluation records the rule evaluation outcome for one extracted
// simple command.
type CommandEvaluation struct {
	Command            SimpleCommand `json:"command"`
	Action             Action        `json:"action"`
	MatchedRuleIndex   int           `json:"matched_rule_index"` // -1 when no rule matched
	MatchedRulePattern string        `json:"matched_rule_pattern,omitempty"`
	Reason             string        `json:"reason"`

	ReasonParts []model.BashApprovalReasonPart `json:"reason_parts,omitempty"` // Reason, for clients that can show the command's words apart
	why         cardtext.Text                  // both of them
}

// Decision is the aggregate verdict returned by a Judge.
type Decision struct {
	Action       Action `json:"action"`
	Mode         string `json:"mode"`
	Opaque       bool   `json:"opaque,omitempty"`
	OpaqueReason string `json:"opaque_reason,omitempty"`
	Reason       string `json:"reason"`

	ReasonParts []model.BashApprovalReasonPart `json:"reason_parts,omitempty"` // as in CommandEvaluation
	why         cardtext.Text

	MatchedRuleIndex      int                 `json:"matched_rule_index"` // earliest matching ask-rule index, or -1
	MatchedRulePattern    string              `json:"matched_rule_pattern,omitempty"`
	TriggerCommands       []string            `json:"trigger_commands,omitempty"`
	Evaluations           []CommandEvaluation `json:"evaluations,omitempty"`
	SuggestedAllowPattern string              `json:"suggested_allow_pattern,omitempty"`
	AllowPatternExactOnly bool                `json:"allow_pattern_exact_only,omitempty"`
	CanAlwaysAllow        bool                `json:"can_always_allow,omitempty"`
}

// Judge is the clean extension seam for deciding allow vs. ask for a parsed
// bash command. RuleEngine implements Judge; a future external classifier or
// webhook judge can implement or wrap Judge without touching actor or
// suspension plumbing.
type Judge interface {
	Evaluate(ctx context.Context, req EvalRequest) (Decision, error)
}
