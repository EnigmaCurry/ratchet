package bashgate

import (
	"context"
	"github.com/EnigmaCurry/ratchet/internal/bashgate/cardtext"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"mvdan.cc/sh/v3/syntax"
)

const (
	// MaxCommandBytes bounds the shell parser input size (DoS guard).
	MaxCommandBytes = 64 * 1024
	// MaxASTNodes bounds total AST nodes visited per ParseCommand call.
	MaxASTNodes = 4096
	// MaxASTDepth bounds AST nesting depth (e.g. deeply nested { ... } groups).
	MaxASTDepth = 64
	// MaxRecursiveShellDepth bounds nested command substitution `$(...)` depth.
	MaxRecursiveShellDepth = 2
)

// RuleEngine implements Judge using mvdan.cc/sh/v3/syntax parsing under a
// strict Safe Subset AST allow-list, a complete bash builtin table, opaque
// execution-wrapper tables, wildcard intersection for dynamic arguments, and
// ordered glob rule matching.
type RuleEngine struct{}

// NewRuleEngine returns the default control-plane bash approval Judge.
func NewRuleEngine() *RuleEngine { return &RuleEngine{} }

// Evaluate applies req.Policy to req.Command.
func (r *RuleEngine) Evaluate(ctx context.Context, req EvalRequest) (Decision, error) {
	d, err := r.evaluate(ctx, req)
	d.Reason, d.ReasonParts = d.why.String(), d.why.Parts()
	for i := range d.Evaluations {
		e := &d.Evaluations[i]
		e.Reason, e.ReasonParts = e.why.String(), e.why.Parts()
	}
	return d, err
}

func (r *RuleEngine) evaluate(_ context.Context, req EvalRequest) (Decision, error) {
	if model.IsFileWriteTool(req.Tool) {
		return evaluateFileWrite(req), nil
	}
	mode := req.Policy.EffectiveMode()
	switch mode {
	case model.BashApprovalModeOff:
		return Decision{
			Action:           ActionAllow,
			Mode:             model.BashApprovalModeOff,
			MatchedRuleIndex: -1,
			why:              say("Approval gate is off."),
		}, nil
	case model.BashApprovalModeAll:
		parsed := req.Parsed
		if parsed == nil {
			p := parseCommandIn(req.Command, req.Cwd, podEnvs{req.PodEnv, req.BotEnv})
			parsed = &p
		}
		triggers := make([]string, 0, len(parsed.Commands))
		for _, c := range parsed.Commands {
			triggers = append(triggers, c.Raw)
		}
		return Decision{
			Action:           ActionAsk,
			Mode:             model.BashApprovalModeAll,
			Opaque:           parsed.Opaque,
			OpaqueReason:     parsed.OpaqueReason,
			why:              say("Pod policy requires approval for all commands."),
			MatchedRuleIndex: -1,
			TriggerCommands:  triggers,
			CanAlwaysAllow:   false,
		}, nil
	case model.BashApprovalModeRules:
		parsed := req.Parsed
		if parsed == nil {
			p := parseCommandIn(req.Command, req.Cwd, podEnvs{req.PodEnv, req.BotEnv})
			parsed = &p
		}
		if parsed.Opaque {
			return Decision{
				Action:           ActionAsk,
				Mode:             model.BashApprovalModeRules,
				Opaque:           true,
				OpaqueReason:     parsed.OpaqueReason,
				why:              say("%s "+OpaqueAdvice, parsed.why.Sentence()),
				MatchedRuleIndex: -1,
				CanAlwaysAllow:   false,
			}, nil
		}
		if len(parsed.Commands) == 0 {
			if !req.HumanStarted {
				return Decision{
					Action:           ActionAsk,
					Mode:             model.BashApprovalModeRules,
					why:              say("Non-human wake requires approval for shell-only statements."),
					MatchedRuleIndex: -1,
					CanAlwaysAllow:   false,
				}, nil
			}
			return Decision{
				Action:           ActionAllow,
				Mode:             model.BashApprovalModeRules,
				why:              say("No executable command to gate."),
				MatchedRuleIndex: -1,
			}, nil
		}

		evals := make([]CommandEvaluation, 0, len(parsed.Commands))
		var triggerCmds []SimpleCommand
		var triggerRaw []string
		earliestAskIdx := -1
		earliestAskPattern := ""
		firstAskReason := none
		exactOnly := false
		outOfReach := false // a rule would not help
		anyDynamicCmd := false

		for _, cmd := range parsed.Commands {
			if cmd.HasDynamicArgs {
				anyDynamicCmd = true
			}
			ev := evaluateSimpleCommand(cmd, req.Policy.Rules, req.HumanStarted, parsed.single)
			evals = append(evals, ev)
			if ev.Action == ActionAsk {
				triggerCmds = append(triggerCmds, cmd)
				triggerRaw = append(triggerRaw, cmd.Raw)
				if firstAskReason == none {
					firstAskReason = ev.why
				}
				if cmd.writes != none {
					exactOnly = true
					outOfReach = outOfReach || !parsed.single
				}
				if ev.MatchedRuleIndex >= 0 {
					if IsDestructivePresetPattern(ev.MatchedRulePattern) {
						exactOnly = true
					}
					if earliestAskIdx == -1 || ev.MatchedRuleIndex < earliestAskIdx {
						earliestAskIdx = ev.MatchedRuleIndex
						earliestAskPattern = ev.MatchedRulePattern
					}
				}
			}
		}

		if len(triggerCmds) > 0 {
			suggested := ""
			canAlwaysAllow := false
			if !anyDynamicCmd && !outOfReach {
				suggested = ProposeAllowPattern(triggerCmds[0])
				for _, c := range triggerCmds[1:] {
					if ProposeAllowPattern(c) != suggested {
						suggested = "" // one rule would not be enough
					}
				}
				canAlwaysAllow = suggested != ""
			}
			return Decision{
				Action:                ActionAsk,
				Mode:                  model.BashApprovalModeRules,
				why:                   firstAskReason,
				MatchedRuleIndex:      earliestAskIdx,
				MatchedRulePattern:    earliestAskPattern,
				TriggerCommands:       triggerRaw,
				Evaluations:           evals,
				SuggestedAllowPattern: suggested,
				AllowPatternExactOnly: exactOnly,
				CanAlwaysAllow:        canAlwaysAllow,
			}, nil
		}

		reason := say("Allowed (no ask rule matched on human-started turn).")
		if !req.HumanStarted {
			reason = say("Allowed by explicit rule.")
		} else if len(evals) == 1 && evals[0].MatchedRuleIndex >= 0 {
			reason = evals[0].why
		}
		return Decision{
			Action:           ActionAllow,
			Mode:             model.BashApprovalModeRules,
			why:              reason,
			MatchedRuleIndex: -1,
			Evaluations:      evals,
		}, nil
	default:
		return Decision{
			Action:           ActionAsk,
			Mode:             mode,
			Opaque:           true,
			OpaqueReason:     say("unknown approval gate mode %s", word(mode)).String(),
			why:              say("Unknown approval gate mode %s.", word(mode)),
			MatchedRuleIndex: -1,
			CanAlwaysAllow:   false,
		}, nil
	}
}

// OpaqueAdvice follows the reason of every command the gate cannot read.
const OpaqueAdvice = "No rule can allow this; approve it once or have it written differently."

// evaluateSimpleCommand applies the rules to one command. A command that can write
// files asks whatever its arguments are, because the gate does not read where
// they go. Only an allow rule without wildcards can cover it, and only when it is
// the whole call (single): a cd in front would change what it does.
func evaluateSimpleCommand(cmd SimpleCommand, rules []model.BashApprovalRule, humanStarted, single bool) CommandEvaluation {
	writerAsks := CommandEvaluation{Command: cmd, Action: ActionAsk, MatchedRuleIndex: -1, why: loneWriterReason(cmd, single)}
	// Dynamic-word wildcard semantics:
	//  - An ALLOW rule NEVER matches a command containing a dynamic word.
	//  - An ASK rule matches if ANY expansion of its wildcards could match the rule.
	if cmd.HasDynamicArgs {
		for idx, rule := range rules {
			if rule.Action != model.BashApprovalActionAsk {
				continue
			}
			if dynamicCommandCouldMatchRule(cmd, rule.Pattern) {
				return CommandEvaluation{
					Command:            cmd,
					Action:             ActionAsk,
					MatchedRuleIndex:   idx,
					MatchedRulePattern: rule.Pattern,
					why:                dynamicMatchReason(cmd, rules, idx),
				}
			}
		}
		if cmd.writes != none {
			return writerAsks
		}
		if humanStarted {
			return CommandEvaluation{
				Command:          cmd,
				Action:           ActionAllow,
				MatchedRuleIndex: -1,
				why:              say("Allowed (no ask rule could match on human-started turn)."),
			}
		}
		return CommandEvaluation{
			Command:          cmd,
			Action:           ActionAsk,
			MatchedRuleIndex: -1,
			why:              say("Non-human wake requires approval for commands with a variable, substitution, wildcard or braces outside of quotes, or a variable in double quotes. Put single quotes around a word that is meant as it stands; then an allow rule can cover the command."),
		}
	}

	// Static command: ordered first-match-wins against raw, basename, and
	// global-flag-normalized forms. ALLOW rules use exact MatchGlob only; ASK
	// rules additionally match GNU long-option prefix abbreviations (Ruling C).
	for idx, rule := range rules {
		if rule.Action == model.BashApprovalActionAllow {
			if !IsLegacyAlwaysAllowRule(rule) && !isFileRule(rule.Pattern) && allowRuleMatches(cmd, rule.Pattern) && (cmd.writes == none || single && !hasRuleWildcard(rule.Pattern)) {
				return CommandEvaluation{
					Command:            cmd,
					Action:             ActionAllow,
					MatchedRuleIndex:   idx,
					MatchedRulePattern: rule.Pattern,
					why:                say("Matched rule #%s (allow %s).", number(idx+1), cardtext.Long(rule.Pattern)),
				}
			}
			continue
		}
		if staticCommandMatchesAskRule(cmd, rule.Pattern) {
			return CommandEvaluation{
				Command:            cmd,
				Action:             ActionAsk,
				MatchedRuleIndex:   idx,
				MatchedRulePattern: rule.Pattern,
				why:                say("Matched rule #%s (ask %s).%s", number(idx+1), cardtext.Long(rule.Pattern), readAs(cmd, rule.Pattern)),
			}
		}
	}
	if cmd.writes != none {
		return writerAsks
	}
	if humanStarted {
		return CommandEvaluation{
			Command:          cmd,
			Action:           ActionAllow,
			MatchedRuleIndex: -1,
			why:              say("No rule matched (allowed on human-started turn)."),
		}
	}
	return CommandEvaluation{
		Command:          cmd,
		Action:           ActionAsk,
		MatchedRuleIndex: -1,
		why:              say("No allow rule matched on non-human wake."),
	}
}

func loneWriterReason(cmd SimpleCommand, single bool) cardtext.Text {
	for cmd.real != nil {
		cmd = *cmd.real
	}
	rule := none
	switch {
	case cmd.HasDynamicArgs:
	case single:
		rule = say(" Only an allow rule for exactly this command, without wildcards, lets it run unasked.")
	default:
		rule = say(" An allow rule for exactly this command counts only when nothing else is in the call.")
	}
	return say("Runs %s.%s", cmd.writes, rule)
}

// readAs says that an ask rule matched the program a command is read as.
func readAs(cmd SimpleCommand, pattern string) cardtext.Text {
	if cmd.real == nil {
		return none
	}
	seen := cmd
	seen.real = nil
	if cmd.HasDynamicArgs && dynamicCommandCouldMatchRule(seen, pattern) || !cmd.HasDynamicArgs && staticCommandMatchesAskRule(seen, pattern) {
		return none
	}
	usual := progText(cmd.real.Program)
	if option, ok := likeRm[cmd.Program]; ok && option != "" {
		usual = say("%s -r", usual)
	}
	return say(" The gate reads %s as %s.", progText(cmd.Program), usual)
}

// dynamicMatchReason says why the ask rule at idx could match cmd.
func dynamicMatchReason(cmd SimpleCommand, rules []model.BashApprovalRule, idx int) cardtext.Text {
	rule := cardtext.Long(rules[idx].Pattern)
	if cmd.leadingGlob == "" {
		return say("Command with shell variable or substitution could match rule #%s (ask %s).%s", number(idx+1), rule, readAs(cmd, rules[idx].Pattern))
	}
	fix := say("; write ./ in front of it instead")
	for _, r := range rules {
		if r.Action == model.BashApprovalActionAsk && dynamicCommandCouldMatchRule(*cmd.dotSlash, r.Pattern) {
			fix = none
		}
	}
	return say("The word %s starts with a wildcard, so it could match a file named like an option, and then rule #%s (ask %s) could apply%s.%s", word(cmd.leadingGlob), number(idx+1), rule, fix, readAs(cmd, rules[idx].Pattern))
}

func staticCommandMatchesAskRule(cmd SimpleCommand, pattern string) bool {
	if MatchGlobForAsk(pattern, cmd.Raw) {
		return true
	}
	if cmd.Basename != "" && cmd.Basename != cmd.Raw && MatchGlobForAsk(pattern, cmd.Basename) {
		return true
	}
	for _, form := range cmd.CanonicalForms {
		if form != "" && MatchGlobForAsk(pattern, form) {
			return true
		}
	}
	return anyTemplateCouldMatch(cmd.askTemplates, pattern) || cmd.real != nil && staticCommandMatchesAskRule(*cmd.real, pattern)
}

func dynamicCommandCouldMatchRule(cmd SimpleCommand, pattern string) bool {
	if len(cmd.Templates) == 0 {
		return true
	}
	return anyTemplateCouldMatch(cmd.Templates, pattern) || anyTemplateCouldMatch(cmd.askTemplates, pattern) ||
		cmd.real != nil && dynamicCommandCouldMatchRule(*cmd.real, pattern)
}

func anyTemplateCouldMatch(tmpls [][]TmplAtom, pattern string) bool {
	for _, tmpl := range tmpls {
		if GlobIntersectsTemplateForAsk(pattern, tmpl) {
			return true
		}
	}
	return false
}

// ParseCommand parses a bash command string with mvdan.cc/sh/v3/syntax and
// validates that EVERY AST node falls inside the Safe Subset allow-list. Any
// node, builtin, exec-wrapper, or construct outside the subset yields Opaque=true.
func ParseCommand(raw string) ParsedCommand { return parseCommandIn(raw, "", podEnvs{}) }

// parseCommandIn also takes the folder the command starts in and the owner's variables.
func parseCommandIn(raw, cwd string, env podEnvs) ParsedCommand {
	out := ParsedCommand{Raw: raw}
	if len(raw) > MaxCommandBytes {
		return opaqueCommand(raw, say("command exceeds the %s-byte parser limit", number(MaxCommandBytes)))
	}
	if strings.TrimSpace(raw) == "" {
		return opaqueCommand(raw, say("command is empty"))
	}
	if reason := checkSourceBytes(raw); reason != none {
		return opaqueCommand(raw, reason)
	}

	parser := syntax.NewParser(syntax.Variant(syntax.LangBash))
	file, err := parser.Parse(strings.NewReader(raw), "")
	if err != nil {
		return opaqueCommand(raw, say("could not be parsed as valid shell syntax (%s)", cardtext.Long(err.Error())))
	}

	if reason := checkSourceLayout(raw, file); reason != none {
		return opaqueCommand(raw, reason)
	}

	paths := gatePathsFor(env)
	p := &astExtractor{raw: raw, dirs: paths.startDir(cwd), podPaths: paths}
	p.extract(file)
	if p.opaque {
		return opaqueCommand(raw, p.opaqueReason)
	}
	out.Commands = p.commands
	out.single = p.totalCmds == 1
	return out
}

func opaqueCommand(raw string, why cardtext.Text) ParsedCommand {
	return ParsedCommand{Raw: raw, Opaque: true, OpaqueReason: why.String(), why: why}
}

// parsedWord represents one shell word extracted from a *syntax.Word.
type parsedWord struct {
	text              string
	dynamic           bool       // true if it contains $VAR, $(...), unquoted glob, or unquoted brace expansion
	unquoted          bool       // true if the word has an unquoted dynamic part (can expand to 0 or multiple words)
	hasUnquotedExp    bool       // true if an unquoted $VAR or $(...) appeared (word-splitting risk)
	hasBrace          bool       // true if an unquoted brace expansion appeared anywhere in the word
	hasMultiWordParam bool       // true if the word contains $@ or $* (can expand to 0 or multiple words even when quoted)
	hasUnquotedGlob   bool       // true if an unquoted glob metacharacter (*, ?, [, ]) appeared
	tilde             bool       // true if the word starts with an unquoted ~ that bash replaces with HOME
	fixedStart        bool       // true if it starts with \{, \[ or \?, so that whatever it becomes starts with that character
	shown             string     // a word that is not fixed text as it was written, but with $(...) for the commands in it
	parts             []TmplAtom // exact literal+wildcard atom sequence for template matching
}

func staticWord(s string) parsedWord {
	atoms := make([]TmplAtom, 0, len(s))
	for _, r := range s {
		atoms = append(atoms, TmplAtom{Kind: TmplLit, Ch: r})
	}
	return parsedWord{text: s, parts: atoms}
}

type wordPosition uint8

const (
	wordPosCmd      wordPosition = iota // argv[0]
	wordPosArg                          // argv[1:], input redir, loop items, assignment values, case subject
	wordPosOutRedir                     // output redirect target or heredoc delimiter (static only)
	wordPosHdoc                         // heredoc body or here-string
	wordPosCasePat                      // case pattern (static only; globs allowed)
)

type astExtractor struct {
	substDepth         int
	nodes              int
	astDepth           int
	opaque             bool
	opaqueReason       cardtext.Text
	commands           []SimpleCommand
	totalCmds          int
	nonStaticCdCmds    int
	hasPathOrInterpRun bool
	pathOrInterpName   string

	// leadingGlobReason is set when an operand such as `*` or `*.go` stands
	// before `--` on an option-checked program. A file named like an option
	// would then be read as one, so the script stays readable only when nothing
	// else in it could have created such a file (see extract).
	leadingGlobReason cardtext.Text
	loopDepth         int
	hasFileRedirect   bool

	// stdinFed is true inside a statement whose standard input is a pipe or a
	// redirection. Command substitutions there read the same input, as in
	// `{ X=$(python3 /dev/stdin); } <<< CODE`.
	stdinFed bool

	dirs          workDirs
	podPaths      *gatePaths                 // nil: the defaults
	commandNumber int                        // commands seen so far
	seen          [neighbours]seenPrograms   // see controlpath.go
	pending       [neighbours][]pendingWrite // writes that matter next to another command
	loopCds       [][]parsedWord             // every cd of the outermost loop
	loopWrites    []func()                   // checks to repeat at the end of the outermost loop

	shape         commandShape // of the statement being read
	openCtx       int          // > 0 inside a redirected compound command or a loop over unknown words
	redir         redirForm    // set by checkRedirect
	redirTo       parsedWord   // the file, set by checkRedirect
	raw           string       // the whole source
	typed         string       // typedText of the statement around
	redirWords    []parsedWord // operators and files of the statements around, for ask rules
	redirOpen     bool
	loopItemsOpen bool // set by checkWordIter

	controlFile bool // what made it opaque is the file that is written: its place is known and it is a control file

	bareVars bool // the script sets variables outside of one command: X=1, export, for
}

func (p *astExtractor) noteLeadingGlob(reason cardtext.Text) {
	if reason == none {
		return
	}
	if p.loopDepth > 0 {
		// A second pass of the loop would see files written by the first one.
		p.failOpaque(reason)
		return
	}
	if p.leadingGlobReason == none {
		p.leadingGlobReason = reason
	}
}

func (p *astExtractor) failOpaque(reason cardtext.Text) {
	if !p.opaque {
		p.opaque = true
		p.opaqueReason = reason
	}
}

func (p *astExtractor) enterNode() bool {
	if p.opaque {
		return false
	}
	p.nodes++
	if p.nodes > MaxASTNodes {
		p.failOpaque(say("command is too long or too complex to read safely"))
		return false
	}
	p.astDepth++
	if p.astDepth > MaxASTDepth {
		p.failOpaque(say("command is too deeply nested to read safely"))
		return false
	}
	return true
}

func (p *astExtractor) leaveNode() {
	if p.astDepth > 0 {
		p.astDepth--
	}
}

func (p *astExtractor) extract(file *syntax.File) {
	p.walkNode(file, false)
	if p.opaque {
		return
	}
	p.settlePending()
	if p.opaque {
		return
	}
	if p.bareVars {
		// `X=1; cmd` changes the environment of cmd when X is already exported.
		for i := range p.commands {
			p.commands[i].shape.open = true
		}
	}
	// An operand glob that starts with a wildcard is readable only when every
	// other command is a static `cd` and nothing is redirected to or from a file.
	if p.leadingGlobReason != none && (p.nonStaticCdCmds > 1 || p.hasFileRedirect) {
		p.failOpaque(p.leadingGlobReason)
		return
	}
	// Safe Subset (j): Run-after-anything rule.
	// If a script runs more than one command (counting nested $(...) and both
	// sides of pipes), any command whose argv[0] contains '/' or that invokes
	// an interpreter with a script file makes the script opaque, unless every
	// OTHER command in the script is `cd` with a static argument.
	if p.totalCmds > 1 && p.hasPathOrInterpRun && p.nonStaticCdCmds > 1 {
		p.failOpaque(say("runs %s alongside other commands in the same script", word(p.pathOrInterpName)))
	}
}

// typedText returns a statement as it stands in the source, without the ; or & behind it
// and the lines of a here-document. It has nothing but what was typed: no values of the Env.
func typedText(raw string, st *syntax.Stmt) string {
	start, end := st.Pos().Offset(), st.Pos().Offset()
	if st.Cmd != nil {
		end = st.Cmd.End().Offset()
	}
	for _, rd := range st.Redirs {
		if rd.Word != nil {
			end = max(end, rd.Word.End().Offset())
		}
	}
	if start > end || end > uint(len(raw)) {
		return ""
	}
	return raw[start:end]
}

func (p *astExtractor) walkStmts(stmts []*syntax.Stmt, hasPipeOrStdin bool) {
	for _, st := range stmts {
		if p.opaque {
			return
		}
		p.walkNode(st, hasPipeOrStdin)
	}
}

// walkNode is the single explicit AST allow-list dispatcher over mvdan.cc/sh/v3/syntax
// node types. Every node type not explicitly permitted in the Safe Subset falls
// through to the default branch and fails opaque.
func (p *astExtractor) walkNode(node syntax.Node, hasPipeOrStdin bool) {
	if node == nil || p.opaque {
		return
	}
	if !p.enterNode() {
		return
	}
	defer p.leaveNode()

	switch n := node.(type) {
	case *syntax.File:
		p.walkStmts(n.Stmts, hasPipeOrStdin)

	case *syntax.Comment:
		// Comments do not execute.

	case *syntax.Stmt:
		if n.Coprocess {
			p.failOpaque(say("uses a shell coprocess operator (|&)"))
			return
		}
		if n.Disown {
			p.failOpaque(say("uses a disown operator"))
			return
		}
		stmtPipeOrStdin := hasPipeOrStdin
		stmtDynHdoc := false
		outerFed := p.stdinFed
		defer func() { p.stdinFed = outerFed }()
		p.stdinFed = p.stdinFed || hasPipeOrStdin
		outerShape, outerCtx, outerRedirs, outerTyped := p.shape, p.openCtx, p.redirWords, p.typed
		defer func() { p.shape, p.openCtx, p.redirWords, p.typed = outerShape, outerCtx, outerRedirs, outerTyped }()
		p.typed = typedText(p.raw, n)
		redirWords := append([]parsedWord(nil), outerRedirs...)
		var redirs commandShape
		for _, rd := range n.Redirs {
			isStdin, dynHdoc := p.checkRedirect(rd)
			if p.opaque {
				return
			}
			redirs.redirs = append(redirs.redirs, p.redir)
			if p.redirTo.text != "" {
				redirWords = append(redirWords, staticWord(p.redir.op), p.redirTo)
			}
			redirs.open = redirs.open || p.redirOpen
			if isStdin {
				stmtPipeOrStdin = true
				p.stdinFed = true // later redirections expand after this one applies
			}
			if dynHdoc {
				stmtDynHdoc = true
			}
		}
		if n.Cmd == nil {
			if len(n.Redirs) > 0 {
				// Redirection-only statement (e.g. `> /tmp/x.sh`) creates/truncates files;
				// count it as a non-cd command for the run-after-anything rule (j).
				p.totalCmds++
				p.nonStaticCdCmds++
			}
			return
		}
		if ce, ok := n.Cmd.(*syntax.CallExpr); ok && len(ce.Args) == 0 && len(n.Redirs) > 0 {
			p.totalCmds++
			p.nonStaticCdCmds++
		}
		if _, simple := n.Cmd.(*syntax.CallExpr); !simple && len(n.Redirs) > 0 {
			p.openCtx++
		}
		p.shape, p.redirWords = redirs, redirWords
		p.walkCommand(n.Cmd, stmtPipeOrStdin, stmtDynHdoc)

	case *syntax.BinaryCmd, *syntax.CallExpr, *syntax.DeclClause,
		*syntax.IfClause, *syntax.WhileClause, *syntax.ForClause,
		*syntax.CaseClause, *syntax.Block, *syntax.Subshell:
		p.walkCommand(n.(syntax.Command), hasPipeOrStdin, false)

	case *syntax.WordIter:
		p.checkWordIter(n)

	case *syntax.CaseItem:
		p.checkCaseItem(n, hasPipeOrStdin)

	case *syntax.Assign:
		p.checkAssign(n, false)

	case *syntax.Redirect:
		p.checkRedirect(n)

	case *syntax.Word:
		p.extractWord(n, wordPosArg)

	case *syntax.Lit:
		// Static literal leaf.

	case *syntax.SglQuoted:
		if n.Dollar {
			p.failOpaque(say("uses ANSI-C quoting ($'...')"))
		}

	case *syntax.DblQuoted:
		if n.Dollar {
			p.failOpaque(say("uses locale quoting ($\"...\")"))
			return
		}
		for _, part := range n.Parts {
			p.walkNode(part, false)
			if p.opaque {
				return
			}
		}

	case *syntax.ParamExp:
		p.checkSimpleParamExp(n)

	case *syntax.CmdSubst:
		p.evalCmdSubst(n)

	// Explicitly disallowed constructs with plain-English card reasons:
	case *syntax.FuncDecl:
		p.failOpaque(say("defines a shell function"))
	case *syntax.TestClause:
		p.failOpaque(say("uses [[ ]] extended test syntax"))
	case *syntax.ArithmCmd:
		p.failOpaque(say("uses a shell arithmetic command (( ... ))"))
	case *syntax.LetClause:
		p.failOpaque(say("uses the shell arithmetic builtin (let)"))
	case *syntax.CoprocClause:
		p.failOpaque(say("uses a shell coprocess (coproc)"))
	case *syntax.TimeClause:
		p.failOpaque(say("uses the time keyword to wrap another command"))
	case *syntax.CStyleLoop:
		p.failOpaque(say("uses a C-style arithmetic for-loop"))
	case *syntax.ArithmExp:
		p.failOpaque(say("uses shell arithmetic expansion $(( ... ))"))
	case *syntax.ProcSubst:
		p.failOpaque(say("uses process substitution (<(...) or >(...))"))
	case *syntax.ExtGlob:
		p.failOpaque(say("uses extended glob syntax"))
	case *syntax.ArrayExpr, *syntax.ArrayElem:
		p.failOpaque(say("uses shell array syntax"))
	default:
		p.failOpaque(say("uses an unsupported shell syntax construct"))
	}
}

func (p *astExtractor) walkCommand(cmd syntax.Command, hasPipeOrStdin, hasDynHdoc bool) {
	if cmd == nil || p.opaque {
		return
	}
	if !p.enterNode() {
		return
	}
	defer p.leaveNode()

	switch n := cmd.(type) {
	case *syntax.BinaryCmd:
		switch n.Op {
		case syntax.AndStmt, syntax.OrStmt:
			p.walkNode(n.X, hasPipeOrStdin)
			p.walkNode(n.Y, hasPipeOrStdin)
		case syntax.Pipe, syntax.PipeAll:
			p.walkNode(n.X, hasPipeOrStdin)
			p.walkNode(n.Y, true)
		default:
			p.failOpaque(say("uses an unsupported compound command operator"))
		}

	case *syntax.CallExpr:
		p.checkCallExpr(n, hasPipeOrStdin, hasDynHdoc)

	case *syntax.DeclClause:
		p.checkDeclClause(n)

	case *syntax.IfClause:
		p.walkStmts(n.Cond, hasPipeOrStdin)
		p.walkStmts(n.Then, hasPipeOrStdin)
		if n.Else != nil {
			p.walkCommand(n.Else, hasPipeOrStdin, false)
		}

	case *syntax.WhileClause:
		if n.Braces || n.Short {
			p.failOpaque(say("uses non-standard while/until syntax"))
			return
		}
		p.loopDepth++
		p.walkStmts(n.Cond, hasPipeOrStdin)
		p.walkStmts(n.Do, hasPipeOrStdin)
		p.leaveLoop()

	case *syntax.ForClause:
		if n.Select {
			p.failOpaque(say("uses a select loop"))
			return
		}
		if n.Foreach || n.Braces || n.Short {
			p.failOpaque(say("uses non-standard for-loop syntax"))
			return
		}
		switch loop := n.Loop.(type) {
		case *syntax.WordIter:
			p.checkWordIter(loop)
		case *syntax.CStyleLoop:
			p.failOpaque(say("uses a C-style arithmetic for-loop"))
			return
		default:
			p.failOpaque(say("uses an unsupported for-loop form"))
			return
		}
		if p.opaque {
			return
		}
		p.loopDepth++
		outerCtx := p.openCtx
		if p.loopItemsOpen {
			p.openCtx++
		}
		p.walkStmts(n.Do, hasPipeOrStdin)
		p.openCtx = outerCtx
		p.leaveLoop()

	case *syntax.CaseClause:
		if n.Braces {
			p.failOpaque(say("uses non-standard case syntax"))
			return
		}
		if n.Word != nil {
			subject := p.extractWord(n.Word, wordPosArg)
			if p.opaque {
				return
			}
			if subject.dynamic {
				p.openCtx++
				defer func() { p.openCtx-- }()
			}
		}
		for _, item := range n.Items {
			p.checkCaseItem(item, hasPipeOrStdin)
			if p.opaque {
				return
			}
		}

	case *syntax.Block:
		p.walkStmts(n.Stmts, hasPipeOrStdin)

	case *syntax.Subshell:
		p.walkStmts(n.Stmts, hasPipeOrStdin)

	case *syntax.FuncDecl:
		p.failOpaque(say("defines a shell function"))
	case *syntax.TestClause:
		p.failOpaque(say("uses [[ ]] extended test syntax"))
	case *syntax.ArithmCmd:
		p.failOpaque(say("uses a shell arithmetic command (( ... ))"))
	case *syntax.LetClause:
		p.failOpaque(say("uses the shell arithmetic builtin (let)"))
	case *syntax.CoprocClause:
		p.failOpaque(say("uses a shell coprocess (coproc)"))
	case *syntax.TimeClause:
		p.failOpaque(say("uses the time keyword to wrap another command"))
	default:
		p.failOpaque(say("uses an unsupported shell command construct"))
	}
}

func (p *astExtractor) checkWordIter(loop *syntax.WordIter) {
	if loop == nil || p.opaque {
		return
	}
	if loop.Name == nil || len(loop.Names) > 0 || loop.Lparen.IsValid() {
		p.failOpaque(say("uses non-standard for-loop syntax"))
		return
	}
	if !isPlainIdent(loop.Name.Value) {
		p.failOpaque(say("uses an invalid loop variable name"))
		return
	}
	if isExecEnvVar(loop.Name.Value) {
		p.failOpaque(say("loop variable %s modifies an execution-affecting environment variable", word(loop.Name.Value)))
		return
	}
	if p.checkSteersSSH(loop.Name.Value); p.opaque {
		return
	}
	open := false
	for _, item := range loop.Items {
		w := p.extractWord(item, wordPosArg)
		if p.opaque {
			return
		}
		open = open || w.dynamic
	}
	p.loopItemsOpen = open || len(loop.Items) == 0
	// A lower-case loop variable is taken for the script's own: programs read
	// upper-case names, and the lower-case ones they do read ask above.
	p.bareVars = p.bareVars || strings.ToLower(loop.Name.Value) != loop.Name.Value
}

func (p *astExtractor) checkCaseItem(item *syntax.CaseItem, hasPipeOrStdin bool) {
	if item == nil || p.opaque {
		return
	}
	if item.Op != 0 && item.Op != syntax.Break {
		p.failOpaque(say("uses a non-standard case fallthrough operator"))
		return
	}
	for _, pat := range item.Patterns {
		p.extractWord(pat, wordPosCasePat)
		if p.opaque {
			return
		}
	}
	p.walkStmts(item.Stmts, hasPipeOrStdin)
}

// checkRedirect validates rd against Safe Subset (b):
// ONLY >, >>, <, &>, &>>, <<, <<-, <<<, and >&/<& with digit or '-'.
// No fd variables ({VAR}>), no process substitution, no dynamic output targets.
func (p *astExtractor) checkRedirect(rd *syntax.Redirect) (isStdin bool, isDynamicHdoc bool) {
	if rd == nil || p.opaque {
		return false, false
	}
	if !p.enterNode() {
		return false, false
	}
	defer p.leaveNode()
	// bash takes a number in front of an operator for a descriptor only up to
	// 2147483647, leading zeros aside; a larger one is an argument. The parser
	// takes any number. One digit is the same for both. (In front of &> both take
	// a number for an argument.)
	if rd.N != nil && !isDigit(rd.N.Value) {
		p.failOpaque(say("puts something other than one digit directly in front of a redirection; bash can read it as an argument"))
		return false, false
	}

	switch rd.Op {
	case syntax.RdrOut, syntax.AppOut, syntax.RdrAll, syntax.AppAll, syntax.RdrIn:
		p.hasFileRedirect = true
	}
	fd := ""
	if rd.N != nil {
		fd = rd.N.Value
	}
	p.redirTo = parsedWord{}
	p.redir, p.redirOpen = redirForm{}, true // here-documents and here-strings cannot be written in a rule
	record := func(w parsedWord) {
		p.redir = redirForm{redirOpText(fd, rd.Op.String()), quoteRuleWord(w.text, w.tilde)}
		p.redirOpen = w.dynamic || w.hasUnquotedGlob
		if rd.Op != syntax.DplOut && rd.Op != syntax.DplIn && w.text != "/dev/null" {
			p.redirTo = w
		}
	}

	switch rd.Op {
	case syntax.RdrOut, syntax.AppOut, syntax.RdrAll, syntax.AppAll:
		if rd.Word == nil {
			p.failOpaque(say("output redirection is missing its target path"))
			return false, false
		}
		w := p.extractWord(rd.Word, wordPosOutRedir)
		if p.opaque {
			return false, false
		}
		p.checkWritten(w, cardtext.New("redirects output to sensitive control file %s"))
		if p.opaque {
			return false, false
		}
		record(w)
		return false, false

	case syntax.RdrIn:
		if rd.Word == nil {
			p.failOpaque(say("input redirection is missing its source path"))
			return true, false
		}
		record(p.extractWord(rd.Word, wordPosArg))
		return true, false

	case syntax.DplOut, syntax.DplIn:
		if rd.Word == nil {
			p.failOpaque(say("file descriptor duplication is missing its target"))
			return rd.Op == syntax.DplIn, false
		}
		w := p.extractWord(rd.Word, wordPosOutRedir)
		if p.opaque {
			return rd.Op == syntax.DplIn, false
		}
		if rd.Word.Lit() != w.text { // bash ends `<&-` at the dash: in `<&-''` the quotes are an argument
			p.failOpaque(say("quotes the target of a file descriptor redirection"))
			return rd.Op == syntax.DplIn, false
		}
		if w.text != "-" && !isDigit(w.text) {
			p.failOpaque(say("file descriptor redirection target %s must be a digit or '-'", word(w.text)))
			return rd.Op == syntax.DplIn, false
		}
		record(w)
		return rd.Op == syntax.DplIn, false

	case syntax.Hdoc, syntax.DashHdoc:
		if rd.Word != nil {
			p.extractWord(rd.Word, wordPosOutRedir)
			if p.opaque {
				return true, false
			}
		}
		dyn := false
		if rd.Hdoc != nil {
			hw := p.extractWord(rd.Hdoc, wordPosHdoc)
			if p.opaque {
				return true, false
			}
			dyn = hw.dynamic
		}
		return true, dyn

	case syntax.WordHdoc:
		dyn := false
		if rd.Word != nil {
			hw := p.extractWord(rd.Word, wordPosHdoc)
			if p.opaque {
				return true, false
			}
			dyn = hw.dynamic
		}
		return true, dyn

	default:
		p.failOpaque(say("uses an unsupported redirection operator"))
		return false, false
	}
}

// checkWritten judges the file of an output redirection, or of write_file and edit_file.
func (p *astExtractor) checkWritten(w parsedWord, sensitive cardtext.Format) {
	if isSensitiveControlPath(w.text) {
		p.controlFile = true
		p.failOpaque(sensitive.With(word(w.text)))
		return
	}
	p.noteWrite(w)
}

func isDigit(s string) bool { return len(s) == 1 && s[0] >= '0' && s[0] <= '9' }

func isSensitiveControlPath(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return true
	}
	cleaned := path.Clean(s)
	homeRel := ""
	if strings.HasPrefix(cleaned, "~/") {
		homeRel = strings.TrimPrefix(cleaned, "~/")
	} else if strings.HasPrefix(cleaned, "/workspace/home/") {
		homeRel = strings.TrimPrefix(cleaned, "/workspace/home/")
	}

	if cleaned == "/workspace/etc" || strings.HasPrefix(cleaned, "/workspace/etc/") {
		return true
	}
	if homeRel != "" {
		switch homeRel {
		case ".bashrc", ".bash_profile", ".profile", ".zshrc", ".zshenv", ".bash_logout":
			return true
		}
		if strings.HasPrefix(homeRel, ".local/bin/") || homeRel == ".local/bin" ||
			strings.HasPrefix(homeRel, ".local/share/mise/") ||
			strings.HasPrefix(homeRel, ".config/mise/") {
			return true
		}
	}

	base := path.Base(cleaned)
	switch base {
	case ".bashrc", ".bash_profile", ".profile", ".zshrc", ".zshenv", ".bash_logout", "bootstrap.sh", "services.toml":
		return true
	}
	if strings.HasPrefix(cleaned, "/etc/profile") || strings.HasPrefix(cleaned, "/etc/bash") || strings.HasPrefix(cleaned, "/etc/cron") {
		return true
	}
	return false
}

// checkAssign validates a variable assignment per Safe Subset (d):
// NAME=word with plain non-exec-env NAME, no +=, no subscripts, no arrays.
// When allowNaked is true (used only for `export NAME`), a naked NAME without
// '=' is also accepted.
func (p *astExtractor) checkAssign(a *syntax.Assign, allowNaked bool) (parsedWord, bool) {
	if a == nil || p.opaque {
		return parsedWord{}, false
	}
	if !p.enterNode() {
		return parsedWord{}, false
	}
	defer p.leaveNode()
	if a.Append {
		p.failOpaque(say("uses append assignment (+=)"))
		return parsedWord{}, false
	}
	if a.Index != nil {
		p.failOpaque(say("uses an array subscript assignment (evaluated as shell arithmetic)"))
		return parsedWord{}, false
	}
	if a.Array != nil {
		p.failOpaque(say("uses a shell array assignment"))
		return parsedWord{}, false
	}
	if a.Name == nil {
		p.failOpaque(say("uses a dynamic or option argument in variable assignment"))
		return parsedWord{}, false
	}
	if a.Naked && !allowNaked {
		p.failOpaque(say("uses a naked variable assignment without '='"))
		return parsedWord{}, false
	}
	varName := a.Name.Value
	if !isPlainIdent(varName) {
		p.failOpaque(say("uses invalid variable name %s", word(varName)))
		return parsedWord{}, false
	}
	if isExecEnvVar(varName) {
		p.failOpaque(say("sets execution-affecting environment variable %s", word(varName)))
		return parsedWord{}, false
	}
	if p.checkSteersSSH(varName); p.opaque {
		return parsedWord{}, false
	}
	if a.Naked {
		return staticWord(varName), true
	}
	if a.Value != nil {
		w := p.extractWord(a.Value, wordPosArg)
		if p.opaque {
			return parsedWord{}, false
		}
		return concatAssignWord(varName, w), true
	}
	return staticWord(varName + "="), true
}

// checkDeclClause enforces Safe Subset (f): ONLY `export NAME` / `export NAME=word`
// with no options and non-exec-env NAME. All other DeclClause builtins (declare,
// typeset, local, readonly, nameref) are opaque.
func (p *astExtractor) checkDeclClause(dc *syntax.DeclClause) {
	variant := ""
	if dc.Variant != nil {
		variant = dc.Variant.Value
	}
	if variant != "export" {
		p.failOpaque(say("uses the shell builtin %s, which this mode does not read", word(variant)))
		return
	}
	for _, a := range dc.Assigns {
		p.checkAssign(a, false)
		if p.opaque {
			return
		}
	}
	if len(dc.Args) == 0 {
		p.failOpaque(say("export without variable arguments is not allowed without approval"))
		return
	}
	p.bareVars = true
	words := []parsedWord{staticWord("export")}
	for _, a := range dc.Args {
		if a.Name == nil {
			p.failOpaque(say("export with options or dynamic variable names is not allowed without approval"))
			return
		}
		w, ok := p.checkAssign(a, true)
		if !ok || p.opaque {
			return
		}
		words = append(words, w)
	}
	p.totalCmds++
	p.nonStaticCdCmds++
	sc := buildSimpleCommand(words, false, p.redirWords, p.paths().home)
	sc.Typed = p.typed
	sc.shape = commandShape{redirs: p.shape.redirs, open: p.shape.open || p.openCtx > 0 || len(p.shape.redirs) > 0}
	p.commands = append(p.commands, sc)
}

func concatAssignWord(varName string, val parsedWord) parsedWord {
	prefix := varName + "="
	atoms := make([]TmplAtom, 0, len(prefix)+len(val.parts))
	for _, r := range prefix {
		atoms = append(atoms, TmplAtom{Kind: TmplLit, Ch: r})
	}
	atoms = append(atoms, val.parts...)
	return parsedWord{
		text:     prefix + val.text,
		dynamic:  val.dynamic,
		unquoted: val.unquoted,
		shown:    prefix + val.shown,
		parts:    coalesceTmplAtoms(atoms),
	}
}

func (p *astExtractor) checkCallExpr(ce *syntax.CallExpr, hasPipeOrStdin, hasDynHdoc bool) {
	shape := p.shape
	shape.open = shape.open || p.openCtx > 0
	for _, a := range ce.Assigns {
		w, _ := p.checkAssign(a, false)
		if p.opaque {
			return
		}
		name, value, _ := strings.Cut(w.text, "=")
		shape.assigns = append(shape.assigns, name+"="+quoteRuleWord(value, false))
		// bash also replaces ~ inside the value of an assignment.
		shape.open = shape.open || w.dynamic || strings.Contains(value, "~")
	}
	if len(ce.Args) == 0 {
		p.bareVars = p.bareVars || len(ce.Assigns) > 0
		return
	}

	// Safe Subset (e): Command name (argv[0]) must be a static literal after
	// quote removal, never dynamic and never containing a glob or brace.
	w0 := p.extractWord(ce.Args[0], wordPosCmd)
	if p.opaque {
		return
	}
	if strings.TrimSpace(w0.text) == "" {
		p.failOpaque(say("has an empty command name"))
		return
	}

	words := make([]parsedWord, 0, len(ce.Args))
	words = append(words, w0)
	for _, arg := range ce.Args[1:] {
		w := p.extractWord(arg, wordPosArg)
		if p.opaque {
			return
		}
		words = append(words, w)
	}

	if p.checkVariablesInWords(words); p.opaque {
		return
	}
	p.shape = shape
	p.inspectCommand(words, hasPipeOrStdin, hasDynHdoc)
}

var (
	assignLikeStart = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\[[^\]]*\])?\+?=`)
	assignTilde     = regexp.MustCompile(`[=:]~`)
)

// extractWord converts a *syntax.Word into a parsedWord under Safe Subset (c)
// and recursively evaluates nested $(...) command substitutions.
func (p *astExtractor) extractWord(w *syntax.Word, pos wordPosition) parsedWord {
	if w == nil || p.opaque {
		return parsedWord{}
	}
	if !p.enterNode() {
		return parsedWord{}
	}
	defer p.leaveNode()
	var textB, shownB strings.Builder
	var atoms []TmplAtom
	dynamic := false
	unquotedDyn := false
	hasUnquotedExp := false
	hasMultiWordParam := false
	hasUnquotedGlob := false
	tilde := false
	fixedStart := false
	assignLike := false // the word starts like NAME=

	appendLit := func(s string) {
		textB.WriteString(s)
		for _, r := range s {
			atoms = append(atoms, TmplAtom{Kind: TmplLit, Ch: r})
		}
	}
	appendWildcard := func(placeholder string, isUnquoted bool) {
		dynamic = true
		if isUnquoted {
			unquotedDyn = true
			hasUnquotedExp = true
		}
		textB.WriteString(placeholder)
		atoms = append(atoms, TmplAtom{Kind: TmplStar})
	}

	// Safe Subset (c) / F12: Check whether ANY *syntax.Lit part in this word
	// contains an unquoted brace expansion (even when brace branches are quoted,
	// e.g. `deploy {'prod','staging'}`). In non-argument positions, brace
	// expansion is opaque; in argument position we still inspect every part
	// (to catch nested $(), $'...', $((...)), etc.) and then collapse the whole
	// word to a single TmplStar wildcard.
	hasBrace := false
	if pos != wordPosHdoc {
		for _, part := range w.Parts {
			if lit, ok := part.(*syntax.Lit); ok && hasUnquotedBrace(lit.Value) {
				hasBrace = true
				break
			}
		}
		if hasBrace && pos != wordPosArg {
			p.failOpaque(bracePosReason(pos))
			return parsedWord{}
		}
	}

	for idx, part := range w.Parts {
		if p.opaque {
			return parsedWord{}
		}
		p.nodes++
		if p.nodes > MaxASTNodes {
			p.failOpaque(say("command is too long or too complex to read safely"))
			return parsedWord{}
		}
		switch pt := part.(type) {
		case *syntax.Lit:
			shownB.WriteString(pt.Value)
			if idx == 0 && strings.HasPrefix(pt.Value, "~") {
				if isUserTargetedTilde(pt.Value) {
					p.failOpaque(say("uses a user-targeted tilde expansion (~user)"))
					return parsedWord{}
				}
				tilde = strings.HasPrefix(pt.Value, "~/") || len(w.Parts) == 1
			}
			if idx == 0 && len(pt.Value) > 1 && pt.Value[0] == '\\' {
				fixedStart = strings.ContainsRune("{[?", rune(pt.Value[1]))
			}
			if pos == wordPosHdoc {
				appendLit(pt.Value)
				continue
			}
			if hasBrace {
				// The text is only for looking at how the word begins. bash takes the
				// backslashes away behind the braces: \-{x,y} becomes -x -y.
				var unused []TmplAtom
				if p.appendUnquotedLit(pt.Value, pos, &textB, &unused) {
					hasUnquotedGlob = true
				}
				continue
			}
			raw := pt.Value
			if pos == wordPosCmd && len(w.Parts) == 1 && raw == "[" {
				appendLit("[")
				continue
			}
			if idx == 0 && pos == wordPosArg {
				assignLike = assignLikeStart.MatchString(raw)
			}
			if assignLike {
				// bash replaces the ~ in `cmd DIR=~/x` and `cmd DIR=a:~/x`, but not in `cmd 'DIR=~/x'`.
				if at := assignTilde.FindStringIndex(raw); at != nil {
					if p.appendUnquotedLit(raw[:at[0]+1], pos, &textB, &atoms) {
						hasUnquotedGlob, unquotedDyn = true, true
					}
					if p.opaque {
						return parsedWord{}
					}
					dynamic = true
					textB.WriteString(raw[at[0]+1:])
					atoms = append(atoms, TmplAtom{Kind: TmplStar})
					continue
				}
			}
			sawGlob := p.appendUnquotedLit(raw, pos, &textB, &atoms)
			if p.opaque {
				return parsedWord{}
			}
			if sawGlob {
				hasUnquotedGlob = true
				if pos == wordPosArg {
					dynamic = true
					unquotedDyn = true
				}
			}

		case *syntax.SglQuoted:
			if pt.Dollar {
				p.failOpaque(say("uses ANSI-C quoting ($'...')"))
				return parsedWord{}
			}
			appendLit(pt.Value)
			shownB.WriteString("'" + pt.Value + "'")

		case *syntax.DblQuoted:
			if pt.Dollar {
				p.failOpaque(say("uses locale quoting ($\"...\")"))
				return parsedWord{}
			}
			shownB.WriteByte('"')
			for _, sub := range pt.Parts {
				if p.opaque {
					return parsedWord{}
				}
				switch s := sub.(type) {
				case *syntax.Lit:
					shownB.WriteString(s.Value)
					appendLit(unescapeDblQuotedLit(s.Value))
				case *syntax.ParamExp:
					if pos != wordPosArg && pos != wordPosHdoc {
						p.failOpaque(dynamicPosReason(pos, say("a variable")))
						return parsedWord{}
					}
					p.checkSimpleParamExp(s)
					if p.opaque {
						return parsedWord{}
					}
					if s.Param != nil && (s.Param.Value == "@" || s.Param.Value == "*") {
						hasMultiWordParam = true
					}
					appendWildcard(formatParamExpPlaceholder(s), false)
					shownB.WriteString(shownParam(s))
				case *syntax.CmdSubst:
					if pos != wordPosArg && pos != wordPosHdoc {
						p.failOpaque(dynamicPosReason(pos, say("command substitution")))
						return parsedWord{}
					}
					p.evalCmdSubst(s)
					if p.opaque {
						return parsedWord{}
					}
					appendWildcard("$(...)", false)
					shownB.WriteString("$(...)")
				case *syntax.ArithmExp:
					p.failOpaque(say("uses shell arithmetic expansion $(( ... ))"))
					return parsedWord{}
				case *syntax.ProcSubst:
					p.failOpaque(say("uses process substitution (<(...) or >(...))"))
					return parsedWord{}
				default:
					p.failOpaque(say("uses an unsupported shell expansion inside double quotes"))
					return parsedWord{}
				}
			}
			shownB.WriteByte('"')

		case *syntax.ParamExp:
			if pos != wordPosArg && pos != wordPosHdoc {
				p.failOpaque(dynamicPosReason(pos, say("a variable")))
				return parsedWord{}
			}
			p.checkSimpleParamExp(pt)
			if p.opaque {
				return parsedWord{}
			}
			if pt.Param != nil && (pt.Param.Value == "@" || pt.Param.Value == "*") {
				hasMultiWordParam = true
			}
			appendWildcard(formatParamExpPlaceholder(pt), pos != wordPosHdoc)
			shownB.WriteString(shownParam(pt))

		case *syntax.CmdSubst:
			if pos != wordPosArg && pos != wordPosHdoc {
				p.failOpaque(dynamicPosReason(pos, say("command substitution")))
				return parsedWord{}
			}
			p.evalCmdSubst(pt)
			if p.opaque {
				return parsedWord{}
			}
			appendWildcard("$(...)", pos != wordPosHdoc)
			shownB.WriteString("$(...)")

		case *syntax.ArithmExp:
			p.failOpaque(say("uses shell arithmetic expansion $(( ... ))"))
			return parsedWord{}

		case *syntax.ProcSubst:
			p.failOpaque(say("uses process substitution (<(...) or >(...))"))
			return parsedWord{}

		case *syntax.ExtGlob:
			p.failOpaque(say("uses extended glob syntax"))
			return parsedWord{}

		default:
			p.failOpaque(say("uses an unsupported shell syntax construct"))
			return parsedWord{}
		}
	}

	if hasBrace {
		if at := rangeAcrossCases(w.Parts); at != "" {
			p.failOpaque(say("uses a range between a small and a capital letter (%s), which can have a backslash and a backquote in it, and these can make bash run what is quoted behind it; write the words out", word(at)))
			return parsedWord{}
		}
		if text := textB.String(); expandsBraces(text) && dollarBeforeText(w.Parts) {
			p.failOpaque(say("uses braces and a $ in one word (%s), of which bash can make a variable or a command; put single quotes around the $, or write the words out", word(text)))
			return parsedWord{}
		}
		return parsedWord{
			text:              textB.String(),
			dynamic:           true,
			unquoted:          true,
			hasUnquotedExp:    hasUnquotedExp,
			hasBrace:          true,
			shown:             shownB.String(),
			hasMultiWordParam: hasMultiWordParam,
			hasUnquotedGlob:   hasUnquotedGlob,
			fixedStart:        fixedStart,
			parts:             []TmplAtom{{Kind: TmplStar}},
		}
	}

	return parsedWord{
		text:              textB.String(),
		dynamic:           dynamic,
		unquoted:          unquotedDyn,
		hasUnquotedExp:    hasUnquotedExp,
		hasBrace:          false,
		hasMultiWordParam: hasMultiWordParam,
		hasUnquotedGlob:   hasUnquotedGlob,
		tilde:             tilde && pos != wordPosHdoc,
		fixedStart:        fixedStart,
		shown:             shownB.String(),
		parts:             coalesceTmplAtoms(atoms),
	}
}

func bracePosReason(pos wordPosition) cardtext.Text {
	switch pos {
	case wordPosCmd:
		return say("uses brace expansion in the command name")
	case wordPosOutRedir:
		return say("uses brace expansion in an output redirection target")
	case wordPosCasePat:
		return say("uses brace expansion in a case pattern")
	default:
		return say("uses brace expansion outside an argument position")
	}
}

func dynamicPosReason(pos wordPosition, kind cardtext.Text) cardtext.Text {
	switch pos {
	case wordPosCmd:
		return say("uses %s in the command name", kind)
	case wordPosOutRedir:
		return say("uses %s in an output redirection target", kind)
	case wordPosCasePat:
		return say("uses %s in a case pattern", kind)
	default:
		return say("uses %s in a static-only position", kind)
	}
}

// checkSimpleParamExp enforces Safe Subset (c): ONLY plain $NAME, ${NAME},
// $1..$9, $@, and $* with ZERO operators, subscripts, slices, indirections,
// or transformations.
func (p *astExtractor) checkSimpleParamExp(pe *syntax.ParamExp) {
	if pe == nil || p.opaque {
		return
	}
	if pe.Index != nil || len(pe.Subscripts) > 0 {
		p.failOpaque(say("uses an array subscript expansion (evaluated as shell arithmetic)"))
		return
	}
	if pe.Slice != nil {
		p.failOpaque(say("uses a substring slice expansion (evaluated as shell arithmetic)"))
		return
	}
	if pe.Excl || pe.Names != 0 {
		p.failOpaque(say("uses indirect variable expansion (${!...})"))
		return
	}
	if pe.Length || pe.Width || pe.IsSet || pe.Flags != nil || pe.NestedParam != nil ||
		pe.Split != syntax.OptUnset || pe.GlobSubst != syntax.OptUnset || pe.RcExpand != syntax.OptUnset ||
		len(pe.Modifiers) > 0 || pe.Repl != nil || pe.Exp != nil {
		p.failOpaque(say("uses a parameter expansion operator (${var...})"))
		return
	}
	if pe.Param == nil || !isAllowedParamName(pe.Param.Value) {
		p.failOpaque(say("uses a special shell parameter expansion"))
		return
	}
}

func isAllowedParamName(v string) bool {
	if isPlainIdent(v) {
		return true
	}
	if len(v) == 1 && ((v[0] >= '1' && v[0] <= '9') || v[0] == '@' || v[0] == '*') {
		return true
	}
	return false
}

func formatParamExpPlaceholder(pe *syntax.ParamExp) string {
	if pe != nil && pe.Param != nil && pe.Param.Value != "" {
		return "$" + pe.Param.Value
	}
	return "$VAR"
}

// shownParam keeps the braces: "${X}s" is not "$Xs".
func shownParam(pe *syntax.ParamExp) string {
	name := formatParamExpPlaceholder(pe)
	if pe.Short {
		return name
	}
	return "${" + name[1:] + "}"
}

func (p *astExtractor) evalCmdSubst(cs *syntax.CmdSubst) {
	if cs == nil || p.opaque {
		return
	}
	if cs.Backquotes {
		p.failOpaque(backquoteReason)
		return
	}
	if cs.TempFile || cs.ReplyVar {
		p.failOpaque(say("uses non-standard command substitution syntax"))
		return
	}
	if p.substDepth >= MaxRecursiveShellDepth {
		p.failOpaque(say("command substitution nesting exceeds depth %s", number(MaxRecursiveShellDepth)))
		return
	}
	p.substDepth++
	p.walkStmts(cs.Stmts, p.stdinFed)
	p.substDepth--
}

func isUserTargetedTilde(s string) bool {
	if !strings.HasPrefix(s, "~") || len(s) == 1 {
		return false
	}
	next := s[1]
	return next != '/' && next != ':'
}

// expandsBraces reports whether bash can make several words of one with braces and this
// text: without a comma or two dots it leaves the braces as they are.
func expandsBraces(text string) bool {
	return strings.Contains(text, ",") || strings.Contains(text, "..")
}

var (
	escapedChar     = regexp.MustCompile(`(?s)\\.`)
	acrossCaseRange = regexp.MustCompile(`\{([a-z]\.\.[A-Z]|[A-Z]\.\.[a-z])(\.\.[^}]*)?\}`)
)

// rangeAcrossCases returns a range like {a..Z} or {Z..a..5} in a word, or "". What stands
// between the capitals and the small letters is in it, [ \ ] ^ _ and a backquote, without
// quotes: b{a..Z..5}'$(m)'\' ends in b\'$(m)'\', which runs m. No other range has such
// characters: the ends are two letters or two numbers, and any other one stays as it is.
// A step can leave them out, but that is not worth a second rule.
func rangeAcrossCases(parts []syntax.WordPart) string {
	for _, part := range parts {
		if lit, ok := part.(*syntax.Lit); ok {
			// As long as the text, so that the place is the same.
			plain := escapedChar.ReplaceAllStringFunc(lit.Value, func(c string) string { return strings.Repeat("\x00", len(c)) })
			if at := acrossCaseRange.FindStringIndex(plain); at != nil {
				return lit.Value[at[0]:at[1]]
			}
		}
	}
	return ""
}

// dollarBeforeText reports whether a $ that is no variable where it stands has something
// behind it. bash expands braces first, as text, and then reads the variables: {$,x}HOME
// is $HOME and xHOME, a{$,.}* has all arguments, and {$,x}{V@P} runs what is in V.
func dollarBeforeText(parts []syntax.WordPart) bool {
	for i, part := range parts {
		lit, ok := part.(*syntax.Lit)
		if !ok {
			continue
		}
		for at := 0; at < len(lit.Value); at++ {
			switch {
			case lit.Value[at] == '\\':
				at++
			case lit.Value[at] == '$' && (at+1 < len(lit.Value) || i+1 < len(parts)):
				return true
			}
		}
	}
	return false
}

func hasUnquotedBrace(s string) bool {
	if s == "{}" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if s[i] == '{' || s[i] == '}' {
			return true
		}
	}
	return false
}

// appendUnquotedLit processes an unquoted *syntax.Lit rune-by-rune:
//   - In wordPosCmd / wordPosOutRedir: unquoted glob metacharacters (*, ?, [, ]) fail opaque.
//   - In wordPosCasePat: globs are static case pattern characters (kept literal).
//   - In wordPosArg (Safe Subset (c) / F8): unquoted globs emit TmplStar wildcards
//     so allow rules never match them and ask rules match conservatively.
func (p *astExtractor) appendUnquotedLit(raw string, pos wordPosition, textB *strings.Builder, atoms *[]TmplAtom) (sawGlob bool) {
	runes := []rune(raw)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if r == '\\' {
			if i+1 < len(runes) {
				if runes[i+1] == '\n' {
					i++
					continue
				}
				i++
				textB.WriteRune(runes[i])
				*atoms = append(*atoms, TmplAtom{Kind: TmplLit, Ch: runes[i]})
				continue
			}
			textB.WriteRune('\\')
			*atoms = append(*atoms, TmplAtom{Kind: TmplLit, Ch: '\\'})
			continue
		}
		if r == '*' || r == '?' || r == '[' {
			if pos == wordPosCmd {
				p.failOpaque(say("uses a wildcard pattern in the command name"))
				return true
			}
			if pos == wordPosOutRedir {
				p.failOpaque(say("uses a wildcard pattern in an output redirection target"))
				return true
			}
			if pos == wordPosCasePat {
				textB.WriteRune(r)
				*atoms = append(*atoms, TmplAtom{Kind: TmplLit, Ch: r})
				continue
			}
			sawGlob = true
			if r == '[' {
				// Consume balanced [...] character class as a single wildcard atom.
				j := i + 1
				if j < len(runes) && (runes[j] == '!' || runes[j] == '^') {
					j++
				}
				first := true
				closed := false
				for j < len(runes) {
					if runes[j] == '\\' && j+1 < len(runes) {
						j += 2
						first = false
						continue
					}
					if runes[j] == ']' && !first {
						closed = true
						break
					}
					first = false
					j++
				}
				if closed {
					inName := !strings.Contains(string(runes[i:j]), "/") // `[a/b]` is no class
					for k := i; k <= j; k++ {
						textB.WriteRune(runes[k])
					}
					*atoms = append(*atoms, TmplAtom{Kind: TmplStar, InName: inName})
					i = j
					continue
				}
			}
			textB.WriteRune(r)
			*atoms = append(*atoms, TmplAtom{Kind: TmplStar, InName: r != '['})
			continue
		}
		textB.WriteRune(r)
		*atoms = append(*atoms, TmplAtom{Kind: TmplLit, Ch: r})
	}
	return sawGlob
}

func unescapeDblQuotedLit(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			switch s[i+1] {
			case '$', '`', '"', '\\':
				i++
				b.WriteByte(s[i])
				continue
			case '\n':
				i++
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func coalesceTmplAtoms(in []TmplAtom) []TmplAtom {
	if len(in) == 0 {
		return nil
	}
	out := make([]TmplAtom, 0, len(in))
	for _, a := range in {
		if a.Kind == TmplStar && len(out) > 0 && out[len(out)-1].Kind == TmplStar {
			out[len(out)-1].InName = out[len(out)-1].InName && a.InName
			continue
		}
		out = append(out, a)
	}
	return out
}

// quotedWords writes a command with its quotes, so that `rm "a b"` and `rm a b` look
// different. It has the words of argv and nothing else: no assignments, no redirections,
// and $(...) for the text of a command substitution.
func quotedWords(words []parsedWord) string {
	out := make([]string, len(words))
	for i, w := range words {
		switch {
		case w.dynamic:
			out[i] = w.shown
		case i == 0:
			out[i] = quoteCommandName(w.text, w.tilde)
		default:
			out[i] = quoteRuleWord(w.text, w.tilde)
		}
	}
	return strings.Join(out, " ")
}

func buildSimpleCommand(words []parsedWord, hasDynamicHdoc bool, redirs []parsedWord, home string) SimpleCommand {
	argv := make([]string, len(words))
	tilde := make([]bool, len(words))
	hasDyn := hasDynamicHdoc
	for i, w := range words {
		argv[i] = w.text
		tilde[i] = w.tilde
		if i > 0 && w.dynamic {
			hasDyn = true
		}
	}
	raw := strings.Join(argv, " ")
	prog := ""
	base := ""
	if len(argv) > 0 {
		prog = filepath.Base(argv[0])
		if prog != argv[0] {
			baseArgv := make([]string, len(argv))
			baseArgv[0] = prog
			copy(baseArgv[1:], argv[1:])
			base = strings.Join(baseArgv, " ")
		}
	}

	sc := SimpleCommand{
		Argv:           argv,
		Tilde:          tilde,
		Raw:            raw,
		Quoted:         quotedWords(words),
		Basename:       base,
		Program:        prog,
		HasDynamicArgs: hasDyn,
	}

	extraWordForms, _ := normalizeCLIGlobalFlags(prog, words)
	sc.askTemplates = buildAskTemplates(prog, words, extraWordForms, redirs, home)
	if fixed, glob := withDotSlash(words); fixed != nil {
		alt := buildSimpleCommand(fixed, hasDynamicHdoc, redirs, home)
		sc.leadingGlob, sc.dotSlash = glob, &alt
	}
	if hasDyn {
		tmpls := make([][]TmplAtom, 0, 2+len(extraWordForms))
		tmpls = append(tmpls, buildWordTemplate(words))
		if base != "" {
			baseWords := append([]parsedWord(nil), words...)
			baseWords[0] = staticWord(prog)
			tmpls = append(tmpls, buildWordTemplate(baseWords))
		}
		for _, ew := range extraWordForms {
			tmpls = append(tmpls, buildWordTemplate(ew))
		}
		sc.Templates = tmpls
	} else if len(extraWordForms) > 0 {
		forms := make([]string, 0, len(extraWordForms))
		for _, ew := range extraWordForms {
			parts := make([]string, len(ew))
			for i, w := range ew {
				parts[i] = w.text
			}
			forms = append(forms, strings.Join(parts, " "))
		}
		sc.CanonicalForms = forms
	}
	return sc
}

// ---------------------------------------------------------------------------
// Loops and cd
// ---------------------------------------------------------------------------

// leaveLoop ends a loop. Its next pass writes relative paths in folders that
// were entered later in the text.
func (p *astExtractor) leaveLoop() {
	p.loopDepth--
	if p.loopDepth > 0 {
		return
	}
	// A pass starts where the last one ended: `cd bin; ...; cd ~/go`. Every round
	// but the last adds a folder, up to maxWorkDirs.
	for before := 0; before != len(p.dirs.known); {
		before = len(p.dirs.known)
		for _, words := range p.loopCds {
			p.noteCd(words)
		}
	}
	for _, check := range p.loopWrites {
		if p.opaque {
			break
		}
		check()
	}
	p.loopWrites, p.loopCds = nil, nil
}

func isStaticCdCommand(words []parsedWord) bool {
	if len(words) == 0 || words[0].text != "cd" {
		return false
	}
	if len(words) == 1 {
		return true
	}
	return len(words) == 2 && !words[1].dynamic && !words[1].hasUnquotedGlob && !strings.HasPrefix(words[1].text, "-")
}
