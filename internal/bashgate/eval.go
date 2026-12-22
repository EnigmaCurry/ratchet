package bashgate

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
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
	// MaxRecursiveShellDepth bounds recursive parsing of static `sh -c '...'`
	// and nested command substitutions `$(...)`.
	MaxRecursiveShellDepth = 2
	// MaxWrapperUnwrapDepth bounds transparent wrapper unwrapping (`env`, `nohup`, ...).
	MaxWrapperUnwrapDepth = 8
)

// RuleEngine implements Judge using mvdan.cc/sh/v3/syntax parsing, fail-closed
// grammars for special-cased wrappers/interpreters, wildcard intersection for
// dynamic arguments, and ordered glob rule matching.
type RuleEngine struct{}

// NewRuleEngine returns the default control-plane bash approval Judge.
func NewRuleEngine() *RuleEngine { return &RuleEngine{} }

// Evaluate applies req.Policy to req.Command.
func (r *RuleEngine) Evaluate(_ context.Context, req EvalRequest) (Decision, error) {
	mode := req.Policy.EffectiveMode()
	switch mode {
	case model.BashApprovalModeOff:
		return Decision{
			Action:           ActionAllow,
			Mode:             model.BashApprovalModeOff,
			MatchedRuleIndex: -1,
			Reason:           "Approval gate is off.",
		}, nil
	case model.BashApprovalModeAll:
		parsed := req.Parsed
		if parsed == nil {
			p := ParseCommand(req.Command)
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
			Reason:           "Pod policy requires approval for all commands.",
			MatchedRuleIndex: -1,
			TriggerCommands:  triggers,
			CanAlwaysAllow:   false,
		}, nil
	case model.BashApprovalModeRules:
		parsed := req.Parsed
		if parsed == nil {
			p := ParseCommand(req.Command)
			parsed = &p
		}
		if parsed.Opaque {
			return Decision{
				Action:           ActionAsk,
				Mode:             model.BashApprovalModeRules,
				Opaque:           true,
				OpaqueReason:     parsed.OpaqueReason,
				Reason:           capitalizeSentence(parsed.OpaqueReason),
				MatchedRuleIndex: -1,
				CanAlwaysAllow:   false,
			}, nil
		}
		if len(parsed.Commands) == 0 {
			if !req.HumanStarted {
				return Decision{
					Action:           ActionAsk,
					Mode:             model.BashApprovalModeRules,
					Reason:           "Non-human wake requires approval for shell-only statements.",
					MatchedRuleIndex: -1,
					CanAlwaysAllow:   false,
				}, nil
			}
			return Decision{
				Action:           ActionAllow,
				Mode:             model.BashApprovalModeRules,
				Reason:           "No executable command to gate.",
				MatchedRuleIndex: -1,
			}, nil
		}

		evals := make([]CommandEvaluation, 0, len(parsed.Commands))
		var triggerCmds []SimpleCommand
		var triggerRaw []string
		earliestAskIdx := -1
		earliestAskPattern := ""
		var firstAskReason string
		exactOnly := false
		anyDynamicCmd := false

		for _, cmd := range parsed.Commands {
			if cmd.HasDynamicArgs {
				anyDynamicCmd = true
			}
			ev := evaluateSimpleCommand(cmd, req.Policy.Rules, req.HumanStarted)
			evals = append(evals, ev)
			if ev.Action == ActionAsk {
				triggerCmds = append(triggerCmds, cmd)
				triggerRaw = append(triggerRaw, cmd.Raw)
				if firstAskReason == "" {
					firstAskReason = ev.Reason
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
			if !anyDynamicCmd {
				suggested = ProposeAllowPattern(triggerCmds[0])
				canAlwaysAllow = suggested != ""
			}
			return Decision{
				Action:                ActionAsk,
				Mode:                  model.BashApprovalModeRules,
				Reason:                firstAskReason,
				MatchedRuleIndex:      earliestAskIdx,
				MatchedRulePattern:    earliestAskPattern,
				TriggerCommands:       triggerRaw,
				Evaluations:           evals,
				SuggestedAllowPattern: suggested,
				AllowPatternExactOnly: exactOnly,
				CanAlwaysAllow:        canAlwaysAllow,
			}, nil
		}

		reason := "Allowed (no ask rule matched on human-started turn)."
		if !req.HumanStarted {
			reason = "Allowed by explicit rule."
		} else if len(evals) == 1 && evals[0].MatchedRuleIndex >= 0 {
			reason = evals[0].Reason
		}
		return Decision{
			Action:           ActionAllow,
			Mode:             model.BashApprovalModeRules,
			Reason:           reason,
			MatchedRuleIndex: -1,
			Evaluations:      evals,
		}, nil
	default:
		return Decision{
			Action:           ActionAsk,
			Mode:             mode,
			Opaque:           true,
			OpaqueReason:     fmt.Sprintf("unknown approval gate mode %q", mode),
			Reason:           fmt.Sprintf("Unknown approval gate mode %q.", mode),
			MatchedRuleIndex: -1,
			CanAlwaysAllow:   false,
		}, nil
	}
}

func capitalizeSentence(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "Command requires approval."
	}
	r := []rune(s)
	if r[0] >= 'a' && r[0] <= 'z' {
		r[0] = r[0] - 'a' + 'A'
	}
	out := string(r)
	if !strings.HasSuffix(out, ".") {
		out += "."
	}
	return out
}

func evaluateSimpleCommand(cmd SimpleCommand, rules []model.BashApprovalRule, humanStarted bool) CommandEvaluation {
	// Dynamic-word wildcard semantics (Item C):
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
					Reason:             fmt.Sprintf("Command with shell variable or substitution could match rule #%d (ask %q).", idx+1, rule.Pattern),
				}
			}
		}
		if humanStarted {
			return CommandEvaluation{
				Command:          cmd,
				Action:           ActionAllow,
				MatchedRuleIndex: -1,
				Reason:           "Allowed (no ask rule could match on human-started turn).",
			}
		}
		return CommandEvaluation{
			Command:          cmd,
			Action:           ActionAsk,
			MatchedRuleIndex: -1,
			Reason:           "Non-human wake requires approval for commands with shell variables or substitutions.",
		}
	}

	// Static command: ordered first-match-wins against raw, basename, and
	// global-flag-normalized forms.
	for idx, rule := range rules {
		if staticCommandMatchesRule(cmd, rule.Pattern) {
			if rule.Action == model.BashApprovalActionAllow {
				return CommandEvaluation{
					Command:            cmd,
					Action:             ActionAllow,
					MatchedRuleIndex:   idx,
					MatchedRulePattern: rule.Pattern,
					Reason:             fmt.Sprintf("Matched rule #%d (allow %q).", idx+1, rule.Pattern),
				}
			}
			return CommandEvaluation{
				Command:            cmd,
				Action:             ActionAsk,
				MatchedRuleIndex:   idx,
				MatchedRulePattern: rule.Pattern,
				Reason:             fmt.Sprintf("Matched rule #%d (ask %q).", idx+1, rule.Pattern),
			}
		}
	}
	if humanStarted {
		return CommandEvaluation{
			Command:          cmd,
			Action:           ActionAllow,
			MatchedRuleIndex: -1,
			Reason:           "No rule matched (allowed on human-started turn).",
		}
	}
	return CommandEvaluation{
		Command:          cmd,
		Action:           ActionAsk,
		MatchedRuleIndex: -1,
		Reason:           "No allow rule matched on non-human wake.",
	}
}

func staticCommandMatchesRule(cmd SimpleCommand, pattern string) bool {
	if MatchGlob(pattern, cmd.Raw) {
		return true
	}
	if cmd.Basename != "" && cmd.Basename != cmd.Raw && MatchGlob(pattern, cmd.Basename) {
		return true
	}
	for _, form := range cmd.CanonicalForms {
		if form != "" && MatchGlob(pattern, form) {
			return true
		}
	}
	return false
}

func dynamicCommandCouldMatchRule(cmd SimpleCommand, pattern string) bool {
	if len(cmd.Templates) == 0 {
		// Conservative fallback if a caller constructed SimpleCommand manually.
		return true
	}
	for _, tmpl := range cmd.Templates {
		if GlobIntersectsTemplate(pattern, tmpl) {
			return true
		}
	}
	return false
}

// ParseCommand parses a bash command string with mvdan.cc/sh/v3/syntax into
// simple commands using fail-closed grammars for special-cased programs and
// wildcard templates for dynamic argument expansions.
func ParseCommand(raw string) ParsedCommand {
	return parseCommandDepth(raw, 0)
}

func parseCommandDepth(raw string, depth int) ParsedCommand {
	out := ParsedCommand{Raw: raw}
	if len(raw) > MaxCommandBytes {
		out.Opaque = true
		out.OpaqueReason = fmt.Sprintf("command exceeds the %d-byte parser limit", MaxCommandBytes)
		return out
	}
	if strings.TrimSpace(raw) == "" {
		out.Opaque = true
		out.OpaqueReason = "command is empty"
		return out
	}
	if reason := checkControlBytes(raw); reason != "" {
		out.Opaque = true
		out.OpaqueReason = reason
		return out
	}

	parser := syntax.NewParser(syntax.Variant(syntax.LangBash))
	file, err := parser.Parse(strings.NewReader(raw), "")
	if err != nil {
		out.Opaque = true
		out.OpaqueReason = fmt.Sprintf("could not be parsed as valid shell syntax (%v)", err)
		return out
	}

	p := &astExtractor{
		depth:           depth,
		pipedStmts:      map[*syntax.Stmt]bool{},
		stdinRedirStmt:  map[*syntax.Stmt]bool{},
		stmtForCmd:      map[syntax.Command]*syntax.Stmt{},
		stmtDynamicHdoc: map[*syntax.Stmt]bool{},
		writtenFiles:    map[string]bool{},
		writtenBases:    map[string]bool{},
	}
	p.extract(file)
	if p.opaque {
		out.Opaque = true
		out.OpaqueReason = p.opaqueReason
		return out
	}
	out.Commands = p.commands
	return out
}

func checkControlBytes(s string) string {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b == 0 {
			return "contains a NUL byte"
		}
		if (b < 0x20 && b != '\t' && b != '\n' && b != '\r') || b == 0x7f {
			return fmt.Sprintf("contains a non-printable control byte (0x%02x)", b)
		}
	}
	return ""
}

// parsedWord represents one shell word extracted from a *syntax.Word.
type parsedWord struct {
	text            string
	dynamic         bool       // true if it contains $VAR, $(...), or unquoted brace expansion
	unquoted        bool       // true if the word has an unquoted dynamic part (can expand to 0 or multiple words)
	hasUnquotedGlob bool       // true if an unquoted glob metacharacter (*, ?, [, ]) appeared
	parts           []TmplAtom // exact literal+wildcard atom sequence for template matching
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
	wordPosArg                          // argv[1:], input redir, loop items, assignment values
	wordPosOutRedir                     // output redirect target
	wordPosHdoc                         // heredoc body
)

type astExtractor struct {
	depth           int
	nodes           int
	astDepth        int
	opaque          bool
	opaqueReason    string
	commands        []SimpleCommand
	pipedStmts      map[*syntax.Stmt]bool
	stdinRedirStmt  map[*syntax.Stmt]bool
	stmtForCmd      map[syntax.Command]*syntax.Stmt
	stmtDynamicHdoc map[*syntax.Stmt]bool
	curDir          string
	writtenFiles    map[string]bool
	writtenBases    map[string]bool
}

func (p *astExtractor) failOpaque(reason string) {
	if !p.opaque {
		p.opaque = true
		p.opaqueReason = reason
	}
}

func markStmtTree(root syntax.Node, target map[*syntax.Stmt]bool) {
	if root == nil {
		return
	}
	syntax.Walk(root, func(n syntax.Node) bool {
		if st, ok := n.(*syntax.Stmt); ok {
			target[st] = true
		}
		return true
	})
}

func (p *astExtractor) extract(file *syntax.File) {
	p.walkNode(file)
}

func (p *astExtractor) walkStmts(stmts []*syntax.Stmt) {
	for _, st := range stmts {
		if p.opaque {
			return
		}
		p.walkNode(st)
	}
}

func (p *astExtractor) walkNode(root syntax.Node) {
	syntax.Walk(root, func(node syntax.Node) bool {
		if node == nil {
			if p.astDepth > 0 {
				p.astDepth--
			}
			return false
		}
		if p.opaque {
			return false
		}
		p.nodes++
		if p.nodes > MaxASTNodes {
			p.failOpaque(fmt.Sprintf("command exceeds the %d AST node complexity limit", MaxASTNodes))
			return false
		}
		p.astDepth++
		if p.astDepth > MaxASTDepth {
			p.failOpaque(fmt.Sprintf("command exceeds the %d AST nesting depth limit", MaxASTDepth))
			return false
		}

		switch n := node.(type) {
		case *syntax.BinaryCmd:
			if n.Op == syntax.Pipe || n.Op == syntax.PipeAll {
				if n.Y != nil {
					markStmtTree(n.Y, p.pipedStmts)
				}
			}

		case *syntax.Stmt:
			if n.Cmd != nil {
				p.stmtForCmd[n.Cmd] = n
			}
			for _, rd := range n.Redirs {
				if isStdinRedirectOp(rd.Op) {
					markStmtTree(n, p.stdinRedirStmt)
				}
				p.checkRedirect(n, rd)
				if p.opaque {
					return false
				}
			}

		case *syntax.Redirect:
			// Already checked in *syntax.Stmt; do not double-walk redir subnodes.
			return false

		case *syntax.FuncDecl:
			p.failOpaque("defines a shell function")
			return false
		case *syntax.CoprocClause:
			p.failOpaque("uses a shell coprocess (coproc)")
			return false
		case *syntax.ArithmCmd:
			p.failOpaque("uses a shell arithmetic command (((...)))")
			return false
		case *syntax.LetClause:
			p.failOpaque("uses the shell arithmetic builtin (let)")
			return false
		case *syntax.ArithmExp:
			p.failOpaque("uses shell arithmetic expansion ($((...)))")
			return false
		case *syntax.ProcSubst:
			p.failOpaque("uses process substitution (<(...) or >(...))")
			return false

		case *syntax.ForClause:
			switch loop := n.Loop.(type) {
			case *syntax.WordIter:
				if loop.Name != nil && isExecEnvVar(loop.Name.Value) {
					p.failOpaque(fmt.Sprintf("loop variable %s modifies an execution-affecting environment variable", loop.Name.Value))
					return false
				}
				for _, item := range loop.Items {
					p.extractWord(item, wordPosArg)
					if p.opaque {
						return false
					}
				}
			case *syntax.CStyleLoop:
				p.failOpaque("uses a C-style arithmetic for-loop")
				return false
			}
			p.walkStmts(n.Do)
			return false

		case *syntax.CaseClause:
			if n.Word != nil {
				p.extractWord(n.Word, wordPosArg)
				if p.opaque {
					return false
				}
			}
			for _, item := range n.Items {
				for _, pat := range item.Patterns {
					p.extractWord(pat, wordPosArg)
					if p.opaque {
						return false
					}
				}
				p.walkStmts(item.Stmts)
				if p.opaque {
					return false
				}
			}
			return false

		case *syntax.TestClause:
			p.checkTestExpr(n.X)
			return false

		case *syntax.DeclClause:
			p.checkDeclClause(n)
			return false

		case *syntax.CallExpr:
			p.checkCallExpr(n)
			return false
		}
		return true
	})
}

func (p *astExtractor) checkTestExpr(expr syntax.TestExpr) {
	if expr == nil || p.opaque {
		return
	}
	switch x := expr.(type) {
	case *syntax.BinaryTest:
		p.checkTestExpr(x.X)
		p.checkTestExpr(x.Y)
	case *syntax.UnaryTest:
		p.checkTestExpr(x.X)
	case *syntax.ParenTest:
		p.checkTestExpr(x.X)
	case *syntax.Word:
		p.extractWord(x, wordPosArg)
	}
}

func isStdinRedirectOp(op syntax.RedirOperator) bool {
	switch op {
	case syntax.RdrIn, syntax.RdrInOut, syntax.Hdoc, syntax.DashHdoc, syntax.WordHdoc:
		return true
	default:
		return false
	}
}

func isOutputRedirectOp(op syntax.RedirOperator) bool {
	switch op {
	case syntax.RdrOut, syntax.AppOut, syntax.ClbOut, syntax.RdrAll, syntax.AppAll, syntax.RdrInOut:
		return true
	default:
		return false
	}
}

func (p *astExtractor) checkRedirect(stmt *syntax.Stmt, rd *syntax.Redirect) {
	if rd == nil || p.opaque {
		return
	}
	if rd.N != nil && strings.HasPrefix(rd.N.Value, "{") {
		p.failOpaque("uses a named file descriptor redirection")
		return
	}
	if rd.Op == syntax.Hdoc || rd.Op == syntax.DashHdoc {
		if rd.Word != nil {
			p.extractWord(rd.Word, wordPosOutRedir)
			if p.opaque {
				return
			}
		}
		if rd.Hdoc != nil {
			hw := p.extractWord(rd.Hdoc, wordPosHdoc)
			if p.opaque {
				return
			}
			if hw.dynamic && stmt != nil {
				p.stmtDynamicHdoc[stmt] = true
			}
		}
		return
	}
	if rd.Op == syntax.WordHdoc {
		if rd.Word != nil {
			hw := p.extractWord(rd.Word, wordPosHdoc)
			if p.opaque {
				return
			}
			if hw.dynamic && stmt != nil {
				p.stmtDynamicHdoc[stmt] = true
			}
		}
		return
	}
	if rd.Word != nil {
		pos := wordPosArg
		if isOutputRedirectOp(rd.Op) {
			pos = wordPosOutRedir
		}
		w := p.extractWord(rd.Word, pos)
		if p.opaque {
			return
		}
		if isOutputRedirectOp(rd.Op) {
			resolved := p.resolvePath(w.text)
			if isSensitiveControlPath(w.text) || isSensitiveControlPath(resolved) {
				p.failOpaque(fmt.Sprintf("redirects output to sensitive control file %q", w.text))
				return
			}
			p.recordWrittenPath(w.text)
		}
		return
	}
	if isOutputRedirectOp(rd.Op) {
		p.failOpaque("output redirection is missing its target path")
	}
}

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

	if cleaned == "/workspace/etc/bootstrap.sh" || cleaned == "/workspace/etc/services.toml" {
		return true
	}
	if strings.HasPrefix(cleaned, "/workspace/etc/") {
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

func (p *astExtractor) checkDeclClause(dc *syntax.DeclClause) {
	variant := ""
	if dc.Variant != nil {
		variant = dc.Variant.Value
	}
	words := []parsedWord{staticWord(variant)}
	for _, a := range dc.Args {
		if a.Name == nil {
			if a.Value != nil {
				w := p.extractWord(a.Value, wordPosArg)
				if p.opaque {
					return
				}
				if w.dynamic {
					p.failOpaque(fmt.Sprintf("%s uses a dynamic flag or variable name", variant))
					return
				}
				if strings.HasPrefix(w.text, "-") && strings.ContainsAny(w.text, "fFn") {
					p.failOpaque(fmt.Sprintf("%s uses function or nameref option %q", variant, w.text))
					return
				}
				if isExecEnvVar(w.text) {
					p.failOpaque(fmt.Sprintf("%s modifies execution-affecting variable %s", variant, w.text))
					return
				}
				words = append(words, w)
			}
			continue
		}
		varName := a.Name.Value
		if isExecEnvVar(varName) {
			p.failOpaque(fmt.Sprintf("%s modifies execution-affecting environment variable %s", variant, varName))
			return
		}
		if a.Index != nil {
			p.failOpaque(fmt.Sprintf("%s uses an array subscript (evaluated as shell arithmetic)", variant))
			return
		}
		if a.Array != nil {
			for _, elem := range a.Array.Elems {
				if elem.Index != nil {
					p.failOpaque(fmt.Sprintf("%s uses an indexed array element (evaluated as shell arithmetic)", variant))
					return
				}
				if elem.Value != nil {
					p.extractWord(elem.Value, wordPosArg)
					if p.opaque {
						return
					}
				}
			}
		}
		if a.Value != nil {
			w := p.extractWord(a.Value, wordPosArg)
			if p.opaque {
				return
			}
			words = append(words, concatAssignWord(varName, w))
		} else {
			words = append(words, staticWord(varName))
		}
	}
	p.commands = append(p.commands, buildSimpleCommand(words))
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
		parts:    coalesceTmplAtoms(atoms),
	}
}

func (p *astExtractor) checkCallExpr(ce *syntax.CallExpr) {
	for _, a := range ce.Assigns {
		if a.Name != nil && isExecEnvVar(a.Name.Value) {
			p.failOpaque(fmt.Sprintf("sets execution-affecting environment variable %s", a.Name.Value))
			return
		}
		if a.Index != nil {
			p.failOpaque("uses an array subscript assignment (evaluated as shell arithmetic)")
			return
		}
		if a.Value != nil {
			p.extractWord(a.Value, wordPosArg)
			if p.opaque {
				return
			}
		}
		if a.Array != nil {
			for _, elem := range a.Array.Elems {
				if elem.Index != nil {
					p.failOpaque("uses an indexed array assignment (evaluated as shell arithmetic)")
					return
				}
				if elem.Value != nil {
					p.extractWord(elem.Value, wordPosArg)
					if p.opaque {
						return
					}
				}
			}
		}
	}

	if len(ce.Args) == 0 {
		return
	}

	// Command name (argv[0]) must always be a static literal (no variables,
	// substitutions, globs, braces, or ANSI-C quoting).
	w0 := p.extractWord(ce.Args[0], wordPosCmd)
	if p.opaque {
		return
	}
	if strings.TrimSpace(w0.text) == "" {
		p.failOpaque("has an empty command name")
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

	stmt := p.stmtForCmd[ce]
	hasPipeOrStdin := stmt != nil && (p.pipedStmts[stmt] || p.stdinRedirStmt[stmt])
	hasDynamicHdoc := stmt != nil && p.stmtDynamicHdoc[stmt]

	p.inspectCommand(words, hasPipeOrStdin, hasDynamicHdoc, 0)
}

// extractWord converts a *syntax.Word into a parsedWord under position-specific
// rules and recursively evaluates any nested $(...) command substitutions.
func (p *astExtractor) extractWord(w *syntax.Word, pos wordPosition) parsedWord {
	if w == nil {
		return parsedWord{}
	}
	var textB strings.Builder
	var atoms []TmplAtom
	dynamic := false
	unquotedDyn := false
	hasUnquotedGlob := false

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
		}
		textB.WriteString(placeholder)
		atoms = append(atoms, TmplAtom{Kind: TmplStar})
	}

	for idx, part := range w.Parts {
		if p.opaque {
			return parsedWord{}
		}
		switch pt := part.(type) {
		case *syntax.Lit:
			if idx == 0 && strings.HasPrefix(pt.Value, "~") {
				if isUserTargetedTilde(pt.Value) {
					p.failOpaque("uses a user-targeted tilde expansion (~user)")
					return parsedWord{}
				}
			}
			// Heredoc bodies are raw text (no quote/brace/glob expansion).
			if pos == wordPosHdoc {
				appendLit(pt.Value)
				continue
			}
			// Check for unquoted globs and unquoted brace expansion.
			raw := pt.Value
			if hasUnquotedBrace(raw) {
				if pos == wordPosCmd {
					p.failOpaque("uses brace expansion in the command name")
					return parsedWord{}
				}
				if pos == wordPosOutRedir {
					p.failOpaque("uses brace expansion in an output redirection target")
					return parsedWord{}
				}
				// Split literal prefix/suffix around brace expressions so
				// e.g. `rm -{r,}f` becomes `"-" * "f"` and `src/{a,b}` becomes `"src/" *`.
				p.appendBraceSegments(raw, &textB, &atoms)
				dynamic = true
				unquotedDyn = true
				continue
			}
			val, sawGlob := unescapeUnquotedLit(raw)
			if sawGlob {
				hasUnquotedGlob = true
				if pos == wordPosCmd {
					p.failOpaque("uses a wildcard pattern in the command name")
					return parsedWord{}
				}
				if pos == wordPosOutRedir {
					p.failOpaque("uses a wildcard pattern in an output redirection target")
					return parsedWord{}
				}
			}
			appendLit(val)

		case *syntax.SglQuoted:
			if pt.Dollar {
				p.failOpaque("uses ANSI-C quoting ($'...')")
				return parsedWord{}
			}
			appendLit(pt.Value)

		case *syntax.DblQuoted:
			if pt.Dollar {
				p.failOpaque("uses locale quoting ($\"...\")")
				return parsedWord{}
			}
			for _, sub := range pt.Parts {
				if p.opaque {
					return parsedWord{}
				}
				switch s := sub.(type) {
				case *syntax.Lit:
					appendLit(unescapeDblQuotedLit(s.Value))
				case *syntax.ParamExp:
					if pos == wordPosCmd {
						p.failOpaque("uses a variable in the command name")
						return parsedWord{}
					}
					if pos == wordPosOutRedir {
						p.failOpaque("uses a variable in an output redirection target")
						return parsedWord{}
					}
					p.inspectParamExp(s)
					if p.opaque {
						return parsedWord{}
					}
					appendWildcard(formatParamExpPlaceholder(s), false)
				case *syntax.CmdSubst:
					if pos == wordPosCmd {
						p.failOpaque("uses command substitution in the command name")
						return parsedWord{}
					}
					if pos == wordPosOutRedir {
						p.failOpaque("uses command substitution in an output redirection target")
						return parsedWord{}
					}
					p.evalCmdSubst(s)
					if p.opaque {
						return parsedWord{}
					}
					appendWildcard("$(...)", false)
				case *syntax.ArithmExp:
					p.failOpaque("uses shell arithmetic expansion ($((...)))")
					return parsedWord{}
				case *syntax.ProcSubst:
					p.failOpaque("uses process substitution (<(...) or >(...))")
					return parsedWord{}
				default:
					p.failOpaque("uses an unsupported shell expansion inside double quotes")
					return parsedWord{}
				}
			}

		case *syntax.ParamExp:
			if pos == wordPosCmd {
				p.failOpaque("uses a variable in the command name")
				return parsedWord{}
			}
			if pos == wordPosOutRedir {
				p.failOpaque("uses a variable in an output redirection target")
				return parsedWord{}
			}
			p.inspectParamExp(pt)
			if p.opaque {
				return parsedWord{}
			}
			appendWildcard(formatParamExpPlaceholder(pt), pos != wordPosHdoc)

		case *syntax.CmdSubst:
			if pos == wordPosCmd {
				p.failOpaque("uses command substitution in the command name")
				return parsedWord{}
			}
			if pos == wordPosOutRedir {
				p.failOpaque("uses command substitution in an output redirection target")
				return parsedWord{}
			}
			p.evalCmdSubst(pt)
			if p.opaque {
				return parsedWord{}
			}
			appendWildcard("$(...)", pos != wordPosHdoc)

		case *syntax.ArithmExp:
			p.failOpaque("uses shell arithmetic expansion ($((...)))")
			return parsedWord{}

		case *syntax.ProcSubst:
			p.failOpaque("uses process substitution (<(...) or >(...))")
			return parsedWord{}

		case *syntax.ExtGlob:
			p.failOpaque("uses extended glob syntax")
			return parsedWord{}

		default:
			p.failOpaque("uses an unsupported shell syntax construct")
			return parsedWord{}
		}
	}

	return parsedWord{
		text:            textB.String(),
		dynamic:         dynamic,
		unquoted:        unquotedDyn,
		hasUnquotedGlob: hasUnquotedGlob,
		parts:           coalesceTmplAtoms(atoms),
	}
}

func (p *astExtractor) inspectParamExp(pe *syntax.ParamExp) {
	if pe == nil || p.opaque {
		return
	}
	// Array subscripts like ${a[$(cmd)]} or ${a[idx]} are evaluated in Bash
	// arithmetic context and can trigger indirect command execution.
	if pe.Index != nil {
		p.failOpaque("uses an array subscript expansion (evaluated as shell arithmetic)")
		return
	}
	// Slice offsets/lengths ${var:off:len} are evaluated in arithmetic context.
	if pe.Slice != nil {
		p.failOpaque("uses a substring slice expansion (evaluated as shell arithmetic)")
		return
	}
	// Parameter transformation/assignment operators like ${VAR:=val} or ${VAR@P}
	// can mutate variables or trigger prompt expansion.
	if pe.Exp != nil {
		switch pe.Exp.Op {
		case syntax.AssignUnset, syntax.AssignUnsetOrNull:
			if pe.Param != nil && isExecEnvVar(pe.Param.Value) {
				p.failOpaque(fmt.Sprintf("assigns execution-affecting variable %s inside parameter expansion", pe.Param.Value))
				return
			}
		case syntax.UpperFirst, syntax.UpperAll, syntax.LowerFirst, syntax.LowerAll,
			syntax.OtherParamOps:
			// ${VAR@P} evaluates prompt expansions ($(...) inside PS1-style values).
			if pe.Exp.Op == syntax.OtherParamOps {
				p.failOpaque("uses parameter transformation operator (${var@...})")
				return
			}
		}
		if pe.Exp.Word != nil {
			p.extractWord(pe.Exp.Word, wordPosArg)
			if p.opaque {
				return
			}
		}
	}
	if pe.Repl != nil {
		if pe.Repl.Orig != nil {
			p.extractWord(pe.Repl.Orig, wordPosArg)
			if p.opaque {
				return
			}
		}
		if pe.Repl.With != nil {
			p.extractWord(pe.Repl.With, wordPosArg)
			if p.opaque {
				return
			}
		}
	}
}

func formatParamExpPlaceholder(pe *syntax.ParamExp) string {
	if pe != nil && pe.Param != nil && pe.Param.Value != "" {
		return "$" + pe.Param.Value
	}
	return "$VAR"
}

func (p *astExtractor) evalCmdSubst(cs *syntax.CmdSubst) {
	if cs == nil || p.opaque {
		return
	}
	if p.depth >= MaxRecursiveShellDepth {
		p.failOpaque(fmt.Sprintf("command substitution nesting exceeds depth %d", MaxRecursiveShellDepth))
		return
	}
	p.depth++
	p.walkStmts(cs.Stmts)
	p.depth--
}

func isUserTargetedTilde(s string) bool {
	if !strings.HasPrefix(s, "~") || len(s) == 1 {
		return false
	}
	next := s[1]
	return next != '/' && next != ':'
}

func hasUnquotedBrace(s string) bool {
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

// appendBraceSegments replaces unquoted {..} spans with TmplStar while keeping
// literal characters outside braces intact so `rm -{r,}f` -> `"-" * "f"` and
// `mkdir -p src/{api,web}` -> `"src/" *`.
func (p *astExtractor) appendBraceSegments(raw string, textB *strings.Builder, atoms *[]TmplAtom) {
	depth := 0
	inBrace := false
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\\' && i+1 < len(raw) {
			i++
			if !inBrace {
				textB.WriteByte(raw[i])
				*atoms = append(*atoms, TmplAtom{Kind: TmplLit, Ch: rune(raw[i])})
			}
			continue
		}
		if raw[i] == '{' {
			if depth == 0 {
				inBrace = true
				textB.WriteString("{...}")
				*atoms = append(*atoms, TmplAtom{Kind: TmplStar})
			}
			depth++
			continue
		}
		if raw[i] == '}' {
			if depth > 0 {
				depth--
				if depth == 0 {
					inBrace = false
				}
			} else {
				// Unmatched closing brace: treat conservatively as wildcard.
				textB.WriteByte('}')
				*atoms = append(*atoms, TmplAtom{Kind: TmplStar})
			}
			continue
		}
		if !inBrace {
			textB.WriteByte(raw[i])
			*atoms = append(*atoms, TmplAtom{Kind: TmplLit, Ch: rune(raw[i])})
		}
	}
}

func unescapeUnquotedLit(s string) (val string, hasGlob bool) {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' {
			if i+1 < len(s) {
				if s[i+1] == '\n' {
					i++
					continue
				}
				i++
				b.WriteByte(s[i])
				continue
			}
			b.WriteByte('\\')
			continue
		}
		switch s[i] {
		case '*', '?', '[', ']':
			hasGlob = true
		}
		b.WriteByte(s[i])
	}
	return b.String(), hasGlob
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
			continue
		}
		out = append(out, a)
	}
	return out
}

func buildWordTemplate(words []parsedWord) []TmplAtom {
	var out []TmplAtom
	for i, w := range words {
		if i > 0 {
			if (w.dynamic && w.unquoted) || (words[i-1].dynamic && words[i-1].unquoted) {
				out = append(out, TmplAtom{Kind: TmplOptSpace})
			} else {
				out = append(out, TmplAtom{Kind: TmplLit, Ch: ' '})
			}
		}
		out = append(out, w.parts...)
	}
	return coalesceTmplAtoms(out)
}

func buildSimpleCommand(words []parsedWord) SimpleCommand {
	argv := make([]string, len(words))
	hasDyn := false
	for i, w := range words {
		argv[i] = w.text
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
		Raw:            raw,
		Basename:       base,
		Program:        prog,
		HasDynamicArgs: hasDyn,
	}

	// Derive global-flag-normalized forms (for git, kubectl, terraform, doctl).
	extraWordForms := normalizeGlobalFlagForms(prog, words)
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
// Path tracking & execution-affecting environment variable deny set
// ---------------------------------------------------------------------------

func (p *astExtractor) resolvePath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, "~") {
		return path.Clean(s)
	}
	if p.curDir != "" {
		return path.Clean(path.Join(p.curDir, s))
	}
	return path.Clean(s)
}

func (p *astExtractor) recordWrittenPath(raw string) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "/dev/null" || s == "-" {
		return
	}
	cleaned := path.Clean(s)
	p.writtenFiles[cleaned] = true
	resolved := p.resolvePath(s)
	if resolved != "" {
		p.writtenFiles[resolved] = true
		p.writtenBases[path.Base(resolved)] = true
	}
	p.writtenBases[path.Base(cleaned)] = true
}

func (p *astExtractor) isWrittenPath(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	cleaned := path.Clean(s)
	if p.writtenFiles[cleaned] {
		return true
	}
	resolved := p.resolvePath(s)
	if resolved != "" && p.writtenFiles[resolved] {
		return true
	}
	if !strings.Contains(s, "/") && p.writtenBases[s] {
		return true
	}
	return false
}

func (p *astExtractor) trackCd(words []parsedWord) {
	idx := 1
	for idx < len(words) && !words[idx].dynamic && strings.HasPrefix(words[idx].text, "-") && words[idx].text != "-" {
		if words[idx].text == "--" {
			idx++
			break
		}
		idx++
	}
	if idx >= len(words) {
		p.curDir = "/workspace/home"
		return
	}
	if words[idx].dynamic {
		// Dynamic cd target: do not pretend we know curDir.
		p.curDir = ""
		return
	}
	target := words[idx].text
	if target == "-" {
		return
	}
	if strings.HasPrefix(target, "~/") {
		target = "/workspace/home/" + strings.TrimPrefix(target, "~/")
	} else if target == "~" {
		target = "/workspace/home"
	}
	if strings.HasPrefix(target, "/") {
		p.curDir = path.Clean(target)
	} else if p.curDir != "" {
		p.curDir = path.Clean(path.Join(p.curDir, target))
	} else {
		p.curDir = path.Clean(target)
	}
}

func (p *astExtractor) checkSensitiveDest(dest string) bool {
	resolved := p.resolvePath(dest)
	if isSensitiveControlPath(dest) || isSensitiveControlPath(resolved) {
		p.failOpaque(fmt.Sprintf("writes or links to sensitive control file %q", dest))
		return true
	}
	p.recordWrittenPath(dest)
	return false
}

func (p *astExtractor) trackFileWritingCommand(prog string, words []parsedWord) {
	switch prog {
	case "tee":
		afterOpts := false
		for i := 1; i < len(words); i++ {
			a := words[i]
			if !afterOpts && !a.dynamic && a.text == "--" {
				afterOpts = true
				continue
			}
			if !afterOpts && !a.dynamic && strings.HasPrefix(a.text, "-") && a.text != "-" {
				continue
			}
			if a.dynamic {
				continue
			}
			if p.checkSensitiveDest(a.text) {
				return
			}
		}

	case "cp", "mv", "install", "ln":
		var pos []parsedWord
		var targetDir string
		afterOpts := false
		for i := 1; i < len(words); i++ {
			a := words[i]
			if !afterOpts && !a.dynamic && a.text == "--" {
				afterOpts = true
				continue
			}
			if !afterOpts && !a.dynamic && strings.HasPrefix(a.text, "-") {
				if a.text == "-t" || a.text == "--target-directory" {
					if i+1 < len(words) && !words[i+1].dynamic {
						targetDir = words[i+1].text
						i++
					}
					continue
				}
				if strings.HasPrefix(a.text, "--target-directory=") {
					targetDir = strings.TrimPrefix(a.text, "--target-directory=")
					continue
				}
				if strings.HasPrefix(a.text, "-t") && len(a.text) > 2 {
					targetDir = a.text[2:]
					continue
				}
				if (prog == "install") && (a.text == "-m" || a.text == "-o" || a.text == "-g" || a.text == "-S") {
					i++
					continue
				}
				if (prog == "cp" || prog == "mv" || prog == "ln") && (a.text == "-S" || a.text == "--suffix") {
					i++
					continue
				}
				continue
			}
			pos = append(pos, a)
		}
		if targetDir != "" {
			for _, src := range pos {
				if src.dynamic {
					continue
				}
				dst := path.Join(targetDir, path.Base(src.text))
				if p.checkSensitiveDest(dst) {
					return
				}
			}
			return
		}
		if len(pos) >= 2 {
			dst := pos[len(pos)-1]
			if !dst.dynamic {
				if p.checkSensitiveDest(dst.text) {
					return
				}
			}
		} else if prog == "ln" && len(pos) == 1 && !pos[0].dynamic {
			// `ln -s /tmp/foo.sh` creates ./foo.sh in current directory.
			dst := path.Base(pos[0].text)
			if p.checkSensitiveDest(dst) {
				return
			}
		}

	case "dd":
		for _, a := range words[1:] {
			if a.dynamic {
				continue
			}
			if strings.HasPrefix(a.text, "of=") {
				dst := strings.TrimPrefix(a.text, "of=")
				if p.checkSensitiveDest(dst) {
					return
				}
			}
		}

	case "curl":
		remoteName := false
		var urls []string
		for i := 1; i < len(words); i++ {
			a := words[i]
			if a.dynamic {
				continue
			}
			switch {
			case a.text == "-o" || a.text == "--output":
				if i+1 < len(words) && !words[i+1].dynamic {
					if p.checkSensitiveDest(words[i+1].text) {
						return
					}
					i++
				}
			case strings.HasPrefix(a.text, "--output="):
				if p.checkSensitiveDest(strings.TrimPrefix(a.text, "--output=")) {
					return
				}
			case strings.HasPrefix(a.text, "-o") && len(a.text) > 2:
				if p.checkSensitiveDest(a.text[2:]) {
					return
				}
			case a.text == "-O" || a.text == "--remote-name" || a.text == "--remote-name-all":
				remoteName = true
			case strings.HasPrefix(a.text, "-") && !strings.HasPrefix(a.text, "--") && len(a.text) > 2:
				// Combined short flags like `curl -so /tmp/x.sh`, `curl -so/tmp/x.sh`, `curl -sLO`.
				flags := a.text[1:]
				for k := 0; k < len(flags); k++ {
					if flags[k] == 'o' {
						if k+1 < len(flags) {
							if p.checkSensitiveDest(flags[k+1:]) {
								return
							}
						} else if i+1 < len(words) && !words[i+1].dynamic {
							if p.checkSensitiveDest(words[i+1].text) {
								return
							}
							i++
						}
						break
					}
					if flags[k] == 'O' {
						remoteName = true
					}
				}
			case !strings.HasPrefix(a.text, "-"):
				urls = append(urls, a.text)
			}
		}
		if remoteName {
			for _, u := range urls {
				base := path.Base(strings.SplitN(u, "?", 2)[0])
				if base != "" && base != "." && base != "/" {
					if p.checkSensitiveDest(base) {
						return
					}
				}
			}
		}

	case "wget":
		explicitOut := false
		var urls []string
		for i := 1; i < len(words); i++ {
			a := words[i]
			if a.dynamic {
				continue
			}
			switch {
			case a.text == "-O" || a.text == "--output-document":
				explicitOut = true
				if i+1 < len(words) && !words[i+1].dynamic {
					if words[i+1].text != "-" && p.checkSensitiveDest(words[i+1].text) {
						return
					}
					i++
				}
			case strings.HasPrefix(a.text, "--output-document="):
				explicitOut = true
				dst := strings.TrimPrefix(a.text, "--output-document=")
				if dst != "-" && p.checkSensitiveDest(dst) {
					return
				}
			case strings.HasPrefix(a.text, "-O") && len(a.text) > 2:
				explicitOut = true
				dst := a.text[2:]
				if dst != "-" && p.checkSensitiveDest(dst) {
					return
				}
			case strings.HasPrefix(a.text, "-") && !strings.HasPrefix(a.text, "--") && len(a.text) > 2:
				// Combined short flags like `wget -qO /tmp/x.sh` or `wget -qO/tmp/x.sh`.
				flags := a.text[1:]
				for k := 0; k < len(flags); k++ {
					if flags[k] == 'O' {
						explicitOut = true
						if k+1 < len(flags) {
							dst := flags[k+1:]
							if dst != "-" && p.checkSensitiveDest(dst) {
								return
							}
						} else if i+1 < len(words) && !words[i+1].dynamic {
							if words[i+1].text != "-" && p.checkSensitiveDest(words[i+1].text) {
								return
							}
							i++
						}
						break
					}
				}
			case !strings.HasPrefix(a.text, "-"):
				urls = append(urls, a.text)
			}
		}
		if !explicitOut {
			for _, u := range urls {
				base := path.Base(strings.SplitN(u, "?", 2)[0])
				if base != "" && base != "." && base != "/" {
					if p.checkSensitiveDest(base) {
						return
					}
				}
			}
		}
	}
}

// isExecEnvVar reports whether name affects program resolution, dynamic
// linking, shell startup, VCS/interpreter hooks, or pager/editor execution
// (Item B expanded deny set).
func isExecEnvVar(name string) bool {
	n := strings.TrimSpace(name)
	if n == "" {
		return false
	}
	switch n {
	case "PATH", "BASH_ENV", "ENV", "IFS", "PROMPT_COMMAND", "CDPATH", "GLOBIGNORE",
		"SHELLOPTS", "BASHOPTS", "PS4", "FPATH", "ZDOTDIR",
		"GCONV_PATH", "HOSTALIASES", "LOCALDOMAIN", "RES_OPTIONS", "TMPDIR",
		"GIT_TEMPLATE_DIR", "GIT_EXEC_PATH", "GIT_PAGER", "GIT_EDITOR",
		"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM",
		"EDITOR", "VISUAL", "PAGER", "MANPAGER",
		"PERL5LIB", "PERLLIB", "PERL5OPT",
		"RUBYLIB", "RUBYOPT",
		"PYTHONPATH", "PYTHONSTARTUP", "PYTHONHOME",
		"NODE_OPTIONS", "NODE_PATH",
		"LESSOPEN", "LESSCLOSE",
		"LUA_INIT", "LUA_PATH", "LUA_CPATH",
		"PHP_INI_SCAN_DIR", "PHPRC",
		"AWKPATH", "AWKLIBPATH":
		return true
	}
	if strings.HasPrefix(n, "LD_") ||
		strings.HasPrefix(n, "DYLD_") ||
		strings.HasPrefix(n, "BASH_FUNC_") ||
		strings.HasPrefix(n, "GIT_CONFIG_") ||
		strings.HasPrefix(n, "GIT_SSH") ||
		strings.HasPrefix(n, "LUA_INIT_") ||
		strings.HasSuffix(n, "_ASKPASS") {
		return true
	}
	return false
}
