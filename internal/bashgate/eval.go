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
	// MaxRecursiveShellDepth bounds recursive parsing of static `sh -c '...'`.
	MaxRecursiveShellDepth = 2
	// MaxWrapperUnwrapDepth bounds transparent wrapper unwrapping (`env`, `nohup`, ...).
	MaxWrapperUnwrapDepth = 8
)

// RuleEngine implements Judge using mvdan.cc/sh/v3/syntax parsing, strict
// static-certainty opacity detection, and ordered glob rule matching.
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
			Reason:           "approval gate is off",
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
			Reason:           "Pod policy requires approval for all commands",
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
				Reason:           "opaque command: " + parsed.OpaqueReason,
				MatchedRuleIndex: -1,
				CanAlwaysAllow:   false,
			}, nil
		}
		if len(parsed.Commands) == 0 {
			if !req.HumanStarted {
				return Decision{
					Action:           ActionAsk,
					Mode:             model.BashApprovalModeRules,
					Reason:           "no executable simple command extracted on non-human wake",
					MatchedRuleIndex: -1,
					CanAlwaysAllow:   false,
				}, nil
			}
			return Decision{
				Action:           ActionAllow,
				Mode:             model.BashApprovalModeRules,
				Reason:           "no executable command to gate",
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

		for _, cmd := range parsed.Commands {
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
			suggested := ProposeAllowPattern(triggerCmds[0])
			canAlways := suggested != "" && len(triggerCmds) == 1
			reason := firstAskReason
			if earliestAskIdx >= 0 {
				reason = fmt.Sprintf("matched rule #%d (ask %q)", earliestAskIdx+1, earliestAskPattern)
			}
			return Decision{
				Action:                ActionAsk,
				Mode:                  model.BashApprovalModeRules,
				Reason:                reason,
				MatchedRuleIndex:      earliestAskIdx,
				MatchedRulePattern:    earliestAskPattern,
				TriggerCommands:       triggerRaw,
				Evaluations:           evals,
				SuggestedAllowPattern: suggested,
				AllowPatternExactOnly: exactOnly,
				CanAlwaysAllow:        canAlways,
			}, nil
		}

		return Decision{
			Action:           ActionAllow,
			Mode:             model.BashApprovalModeRules,
			Reason:           "all simple commands allowed",
			MatchedRuleIndex: -1,
			Evaluations:      evals,
		}, nil
	default:
		return Decision{
			Action:           ActionAsk,
			Mode:             mode,
			Opaque:           true,
			OpaqueReason:     fmt.Sprintf("unknown bash approval mode %q", mode),
			Reason:           fmt.Sprintf("unknown bash approval mode %q", mode),
			MatchedRuleIndex: -1,
			CanAlwaysAllow:   false,
		}, nil
	}
}

func evaluateSimpleCommand(cmd SimpleCommand, rules []model.BashApprovalRule, humanStarted bool) CommandEvaluation {
	// Certainty guard: a command marked HasDynamicArgs must NEVER match an allow
	// rule (conservatively ask).
	for i, rule := range rules {
		if matchesSimpleCommand(rule.Pattern, cmd) {
			if rule.Action == model.BashApprovalActionAllow {
				if cmd.HasDynamicArgs {
					return CommandEvaluation{
						Command:          cmd,
						Action:           ActionAsk,
						MatchedRuleIndex: -1,
						Reason:           "command has dynamic parts; cannot match allow rule",
					}
				}
				return CommandEvaluation{
					Command:            cmd,
					Action:             ActionAllow,
					MatchedRuleIndex:   i,
					MatchedRulePattern: rule.Pattern,
					Reason:             fmt.Sprintf("matched rule #%d (allow %q)", i+1, rule.Pattern),
				}
			}
			return CommandEvaluation{
				Command:            cmd,
				Action:             ActionAsk,
				MatchedRuleIndex:   i,
				MatchedRulePattern: rule.Pattern,
				Reason:             fmt.Sprintf("matched rule #%d (ask %q)", i+1, rule.Pattern),
			}
		}
	}
	if cmd.HasDynamicArgs {
		return CommandEvaluation{
			Command:          cmd,
			Action:           ActionAsk,
			MatchedRuleIndex: -1,
			Reason:           "command has dynamic parts",
		}
	}
	if humanStarted {
		return CommandEvaluation{
			Command:          cmd,
			Action:           ActionAllow,
			MatchedRuleIndex: -1,
			Reason:           "no rule matched (human-started turn)",
		}
	}
	return CommandEvaluation{
		Command:          cmd,
		Action:           ActionAsk,
		MatchedRuleIndex: -1,
		Reason:           "no rule matched (non-human wake requires explicit allow rule)",
	}
}

func matchesSimpleCommand(pattern string, cmd SimpleCommand) bool {
	if MatchGlob(pattern, cmd.Raw) {
		return true
	}
	if cmd.Basename != "" && cmd.Basename != cmd.Raw && MatchGlob(pattern, cmd.Basename) {
		return true
	}
	return false
}

// ParseCommand parses a bash command string with mvdan.cc/sh/v3/syntax into
// simple commands under the strict static-certainty rule: anything whose real
// bash semantics could differ from the static literal reading fails opaque.
func ParseCommand(raw string) ParsedCommand {
	return parseCommandDepth(raw, 0)
}

func parseCommandDepth(raw string, depth int) ParsedCommand {
	out := ParsedCommand{Raw: raw}
	if len(raw) > MaxCommandBytes {
		out.Opaque = true
		out.OpaqueReason = fmt.Sprintf("command exceeds %d byte parser limit", MaxCommandBytes)
		return out
	}
	if strings.TrimSpace(raw) == "" {
		out.Opaque = true
		out.OpaqueReason = "empty command"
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
		out.OpaqueReason = fmt.Sprintf("shell parse error: %v", err)
		return out
	}

	p := &astExtractor{
		depth:          depth,
		pipedStmts:     map[*syntax.Stmt]bool{},
		stdinRedirStmt: map[*syntax.Stmt]bool{},
		stmtForCmd:     map[syntax.Command]*syntax.Stmt{},
		writtenFiles:   map[string]bool{},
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
			return "NUL byte in command"
		}
		if (b < 0x20 && b != '\t' && b != '\n' && b != '\r') || b == 0x7f {
			return fmt.Sprintf("control byte 0x%02x in command", b)
		}
	}
	return ""
}

type astExtractor struct {
	depth          int
	nodes          int
	astDepth       int
	opaque         bool
	opaqueReason   string
	commands       []SimpleCommand
	pipedStmts     map[*syntax.Stmt]bool
	stdinRedirStmt map[*syntax.Stmt]bool
	stmtForCmd     map[syntax.Command]*syntax.Stmt
	curDir         string
	writtenFiles   map[string]bool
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
	syntax.Walk(file, func(node syntax.Node) bool {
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
			p.failOpaque(fmt.Sprintf("command exceeds %d AST node complexity limit", MaxASTNodes))
			return false
		}
		p.astDepth++
		if p.astDepth > MaxASTDepth {
			p.failOpaque(fmt.Sprintf("command exceeds %d AST nesting depth limit", MaxASTDepth))
			return false
		}

		switch n := node.(type) {
		case *syntax.BinaryCmd:
			if n.Op == syntax.Pipe || n.Op == syntax.PipeAll {
				// Propagate piped stdin into compound groups/subshells/clauses on Y.
				markStmtTree(n.Y, p.pipedStmts)
			}
		case *syntax.Stmt:
			if n.Cmd != nil {
				p.stmtForCmd[n.Cmd] = n
			}
			for _, rd := range n.Redirs {
				if isStdinRedirectOp(rd.Op) {
					// Propagate heredoc/herestring/stdin redirection into nested
					// compound statements (e.g. `{ bash --norc; } <<< '...'`, `(python3) <<EOF`).
					markStmtTree(n, p.stdinRedirStmt)
				}
			}
		case *syntax.CmdSubst:
			p.failOpaque("command substitution $(...)")
			return false
		case *syntax.ProcSubst:
			p.failOpaque("process substitution <(...)/ >(...)")
			return false
		case *syntax.ArithmExp:
			p.failOpaque("arithmetic expansion $((...))")
			return false
		case *syntax.ParamExp:
			p.failOpaque("parameter expansion $VAR/${...}")
			return false
		case *syntax.FuncDecl:
			p.failOpaque("shell function definition")
			return false
		case *syntax.CoprocClause:
			p.failOpaque("coproc clause")
			return false
		case *syntax.ArithmCmd:
			p.failOpaque("arithmetic command ((...))")
			return false
		case *syntax.LetClause:
			p.failOpaque("let clause")
			return false
		case *syntax.Redirect:
			p.checkRedirect(n)
			if p.opaque {
				return false
			}
		case *syntax.DeclClause:
			p.checkDeclClause(n)
			if p.opaque {
				return false
			}
		case *syntax.CallExpr:
			p.checkCallExpr(n)
			if p.opaque {
				return false
			}
		}
		return true
	})
}

func isStdinRedirectOp(op syntax.RedirOperator) bool {
	switch op {
	case syntax.Hdoc, syntax.DashHdoc, syntax.WordHdoc, syntax.RdrIn, syntax.RdrInOut:
		return true
	default:
		return false
	}
}

func isOutputRedirectOp(op syntax.RedirOperator) bool {
	switch op {
	case syntax.RdrOut, syntax.AppOut, syntax.RdrClob, syntax.RdrInOut, syntax.RdrAll, syntax.AppAll:
		return true
	default:
		return false
	}
}

func (p *astExtractor) resolveWithCurDir(target string) string {
	s := strings.TrimSpace(target)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "~/") {
		return path.Clean("/workspace/home/" + strings.TrimPrefix(s, "~/"))
	}
	if strings.HasPrefix(s, "/") {
		return path.Clean(s)
	}
	if p.curDir != "" {
		return path.Clean(path.Join(p.curDir, s))
	}
	return path.Clean(s)
}

func (p *astExtractor) recordWrittenPath(target string) {
	if target == "" || target == "/dev/null" || target == "/dev/stdout" || target == "/dev/stderr" {
		return
	}
	cleaned := path.Clean(target)
	p.writtenFiles[cleaned] = true
	if resolved := p.resolveWithCurDir(target); resolved != "" {
		p.writtenFiles[resolved] = true
	}
	if !strings.Contains(cleaned, "/") {
		p.writtenFiles["./"+cleaned] = true
	}
}

func (p *astExtractor) isWrittenPath(candidate string) bool {
	if len(p.writtenFiles) == 0 || candidate == "" {
		return false
	}
	cleaned := path.Clean(candidate)
	if p.writtenFiles[cleaned] {
		return true
	}
	if resolved := p.resolveWithCurDir(candidate); resolved != "" && p.writtenFiles[resolved] {
		return true
	}
	if strings.HasPrefix(candidate, "./") && p.writtenFiles[strings.TrimPrefix(candidate, "./")] {
		return true
	}
	return false
}

func (p *astExtractor) checkRedirect(rd *syntax.Redirect) {
	if rd.Word != nil {
		// Enforce static certainty on ALL redirection targets (input and output),
		// catching $'...', $"...", unquoted braces, tilde-with-user, etc.
		target, info := extractCertainWord(rd.Word)
		if info.reason != "" {
			p.failOpaque("redirection target: " + info.reason)
			return
		}
		if isOutputRedirectOp(rd.Op) {
			if info.hasUnquotedGlob {
				p.failOpaque("output redirection to glob target")
				return
			}
			if target == "/dev/null" || target == "/dev/stdout" || target == "/dev/stderr" {
				return
			}
			resolved := p.resolveWithCurDir(target)
			if isSensitiveControlPath(target) || isSensitiveControlPath(resolved) {
				p.failOpaque(fmt.Sprintf("output redirection to shell or workspace control file %q", target))
				return
			}
			p.recordWrittenPath(target)
		}
		return
	}
	if isOutputRedirectOp(rd.Op) {
		p.failOpaque("output redirection with missing target")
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
	argv := []string{variant}
	for _, a := range dc.Args {
		if a.Name == nil {
			if a.Value != nil {
				val, info := extractCertainWord(a.Value)
				if info.reason != "" {
					p.failOpaque(fmt.Sprintf("%s: %s", variant, info.reason))
					return
				}
				if strings.HasPrefix(val, "-") && strings.ContainsAny(val, "fFn") {
					p.failOpaque(fmt.Sprintf("%s with function/nameref flag %q", variant, val))
					return
				}
				if isExecEnvVar(val) {
					p.failOpaque(fmt.Sprintf("%s modifies execution variable %q", variant, val))
					return
				}
				argv = append(argv, val)
			}
			continue
		}
		varName := a.Name.Value
		if isExecEnvVar(varName) {
			p.failOpaque(fmt.Sprintf("%s modifies execution environment variable %s", variant, varName))
			return
		}
		if a.Value != nil {
			val, info := extractCertainWord(a.Value)
			if info.reason != "" {
				p.failOpaque(fmt.Sprintf("%s %s: %s", variant, varName, info.reason))
				return
			}
			argv = append(argv, varName+"="+val)
		} else {
			argv = append(argv, varName)
		}
	}
	p.commands = append(p.commands, buildSimpleCommand(argv))
}

func (p *astExtractor) checkCallExpr(ce *syntax.CallExpr) {
	for _, a := range ce.Assigns {
		if a.Name != nil && isExecEnvVar(a.Name.Value) {
			p.failOpaque(fmt.Sprintf("sets execution environment variable %s", a.Name.Value))
			return
		}
		if a.Value != nil {
			if _, info := extractCertainWord(a.Value); info.reason != "" {
				p.failOpaque("assignment value: " + info.reason)
				return
			}
		}
	}

	if len(ce.Args) == 0 {
		return
	}

	// Certainty rule: argv[0] AND every argument must be static literals after
	// quote removal; unquoted glob is disallowed in argv[0] (allowed in args).
	cmd0, info0 := extractCertainWord(ce.Args[0])
	if info0.reason != "" {
		p.failOpaque("command name: " + info0.reason)
		return
	}
	if info0.hasUnquotedGlob {
		p.failOpaque("glob metacharacter in command name")
		return
	}
	if strings.TrimSpace(cmd0) == "" {
		p.failOpaque("empty command name")
		return
	}

	argv := make([]string, 0, len(ce.Args))
	argv = append(argv, cmd0)
	for _, w := range ce.Args[1:] {
		val, info := extractCertainWord(w)
		if info.reason != "" {
			p.failOpaque("argument: " + info.reason)
			return
		}
		argv = append(argv, val)
	}

	stmt := p.stmtForCmd[ce]
	hasPipeOrStdin := stmt != nil && (p.pipedStmts[stmt] || p.stdinRedirStmt[stmt])

	p.inspectCommand(argv, hasPipeOrStdin, 0)
}

func (p *astExtractor) inspectCommand(argv []string, hasPipeOrStdin bool, unwrapDepth int) {
	if p.opaque || len(argv) == 0 {
		return
	}
	if unwrapDepth > MaxWrapperUnwrapDepth {
		p.failOpaque("command wrapper nesting exceeds limit")
		return
	}
	if strings.TrimSpace(argv[0]) == "" {
		p.failOpaque("empty command name")
		return
	}
	if strings.ContainsAny(argv[0], "*?[]") {
		p.failOpaque("glob metacharacter in command name")
		return
	}

	// Write-then-execute check: if argv[0] was written earlier in this script.
	if p.isWrittenPath(argv[0]) {
		p.failOpaque(fmt.Sprintf("executes file %q written earlier in the same script", argv[0]))
		return
	}

	prog := filepath.Base(argv[0])

	// Track `cd <dir>` so relative writes later in the script resolve accurately
	// (e.g., `cd /workspace/home/.local/bin && echo ... > mycmd`).
	if prog == "cd" {
		p.trackCd(argv)
	}

	// Track files written by tee/cp/mv/install/dd/curl/wget inside this script.
	p.trackFileWritingCommand(prog, argv)

	// 1. Opaque shell meta-builtins & variable-mutation builtins (ruling 2).
	switch prog {
	case "eval", "source", ".", "trap", "alias", "enable", "bind", "shopt", "builtin", "fc", "hash", "compgen", "complete":
		p.failOpaque(fmt.Sprintf("opaque shell builtin %q", prog))
		return
	case "printf":
		if reason := checkPrintfBuiltin(argv); reason != "" {
			p.failOpaque(reason)
			return
		}
	case "read":
		if reason := checkReadBuiltin(argv); reason != "" {
			p.failOpaque(reason)
			return
		}
	case "mapfile", "readarray":
		if reason := checkMapfileBuiltin(argv); reason != "" {
			p.failOpaque(reason)
			return
		}
	case "exec":
		restIdx := 1
		if restIdx < len(argv) && argv[restIdx] == "--" {
			restIdx++
		}
		if restIdx >= len(argv) || strings.HasPrefix(argv[restIdx], "-") {
			p.failOpaque("opaque exec builtin")
			return
		}
		p.inspectCommand(argv[restIdx:], hasPipeOrStdin, unwrapDepth+1)
		return
	}

	// 2. Busybox / Toybox multi-call binary unwrapping.
	if (prog == "busybox" || prog == "toybox") && len(argv) >= 2 {
		p.inspectCommand(argv[1:], hasPipeOrStdin, unwrapDepth+1)
		return
	}

	// 3. Inline-script wrappers (`script -c`, `su -c`, `flock -c`, `watch`).
	if handled := p.inspectScriptStringWrapper(prog, argv, hasPipeOrStdin, unwrapDepth); handled {
		return
	}

	// 4. Transparent wrappers that run an argv slice (ruling 4).
	if unwrappedIdx, keepOuter, ok, opaqueReason := unwrapWrapper(prog, argv); opaqueReason != "" {
		p.failOpaque(opaqueReason)
		return
	} else if ok {
		if keepOuter {
			p.commands = append(p.commands, buildSimpleCommand(argv))
		}
		if unwrappedIdx < len(argv) {
			p.inspectCommand(argv[unwrappedIdx:], hasPipeOrStdin, unwrapDepth+1)
		}
		return
	}

	// 5. Shell interpreters (sh, bash, dash, zsh, ksh, ash, fish, csh, tcsh, rbash, rksh).
	if isShellInterpreter(prog) {
		if hasPipeOrStdin {
			p.failOpaque(fmt.Sprintf("piped or redirected stdin to shell interpreter %q", prog))
			return
		}
		p.inspectShellInterpreter(prog, argv)
		return
	}

	// 6. Exec-capable tools (`xargs`, `parallel`, `find -exec/-execdir/-ok/-okdir/-delete`).
	if prog == "xargs" || prog == "parallel" {
		p.failOpaque(fmt.Sprintf("exec-capable tool %q", prog))
		return
	}
	if prog == "find" {
		for _, a := range argv[1:] {
			switch a {
			case "-exec", "-execdir", "-ok", "-okdir", "-delete":
				p.failOpaque(fmt.Sprintf("find with %s performs direct execution or deletion", a))
				return
			}
		}
	}

	// 7. awk/gawk/mawk/nawk: always opaque (ruling 3).
	if prog == "awk" || prog == "gawk" || prog == "mawk" || prog == "nawk" {
		p.failOpaque(fmt.Sprintf("awk interpreter %q is opaque", prog))
		return
	}

	// 8. sed/gsed: opaque on `e` command/flag, `-f`/`--file`, or `w`/`W`/`r`/`R` file I/O (ruling 3).
	if prog == "sed" || prog == "gsed" {
		if reason := checkSedCommand(argv); reason != "" {
			p.failOpaque(reason)
			return
		}
	}

	// 9. Code interpreters (python/perl/ruby/node/php/lua): opaque on stdin,
	// inline-code flags (any combined spelling), or write-then-run script file.
	if isCodeInterpreter(prog) {
		if hasPipeOrStdin {
			p.failOpaque(fmt.Sprintf("piped or redirected stdin to interpreter %q", prog))
			return
		}
		if reason := checkInlineInterpreterEval(prog, argv); reason != "" {
			p.failOpaque(reason)
			return
		}
		for _, a := range argv[1:] {
			if p.isWrittenPath(a) {
				p.failOpaque(fmt.Sprintf("%s executes script %q written earlier in the same script", prog, a))
				return
			}
		}
	}

	p.commands = append(p.commands, buildSimpleCommand(argv))
}

func (p *astExtractor) trackCd(argv []string) {
	target := ""
	for i := 1; i < len(argv); i++ {
		if argv[i] == "--" {
			if i+1 < len(argv) {
				target = argv[i+1]
			}
			break
		}
		if strings.HasPrefix(argv[i], "-") && argv[i] != "-" {
			continue
		}
		target = argv[i]
		break
	}
	if target == "" || target == "~" {
		p.curDir = "/workspace/home"
		return
	}
	if target == "-" {
		return
	}
	p.curDir = p.resolveWithCurDir(target)
}

func (p *astExtractor) trackFileWritingCommand(prog string, argv []string) {
	switch prog {
	case "tee":
		for i := 1; i < len(argv); i++ {
			if argv[i] == "--" {
				for _, a := range argv[i+1:] {
					p.recordWrittenPath(a)
				}
				break
			}
			if strings.HasPrefix(argv[i], "-") {
				continue
			}
			if resolved := p.resolveWithCurDir(argv[i]); isSensitiveControlPath(argv[i]) || isSensitiveControlPath(resolved) {
				p.failOpaque(fmt.Sprintf("tee writes to control file %q", argv[i]))
				return
			}
			p.recordWrittenPath(argv[i])
		}
	case "cp", "mv", "install":
		var pos []string
		for i := 1; i < len(argv); i++ {
			a := argv[i]
			if a == "-t" || a == "--target-directory" {
				if i+1 < len(argv) {
					i++
					p.recordWrittenPath(argv[i])
				}
				continue
			}
			if strings.HasPrefix(a, "--target-directory=") {
				p.recordWrittenPath(strings.TrimPrefix(a, "--target-directory="))
				continue
			}
			if a == "--" {
				pos = append(pos, argv[i+1:]...)
				break
			}
			if strings.HasPrefix(a, "-") {
				continue
			}
			pos = append(pos, a)
		}
		if len(pos) >= 2 {
			dst := pos[len(pos)-1]
			if resolved := p.resolveWithCurDir(dst); isSensitiveControlPath(dst) || isSensitiveControlPath(resolved) {
				p.failOpaque(fmt.Sprintf("%s writes to control path %q", prog, dst))
				return
			}
			p.recordWrittenPath(dst)
		}
	case "dd":
		for _, a := range argv[1:] {
			if strings.HasPrefix(a, "of=") {
				dst := strings.TrimPrefix(a, "of=")
				p.recordWrittenPath(dst)
			}
		}
	case "curl":
		for i := 1; i < len(argv); i++ {
			if (argv[i] == "-o" || argv[i] == "--output") && i+1 < len(argv) {
				p.recordWrittenPath(argv[i+1])
				i++
			}
		}
	case "wget":
		for i := 1; i < len(argv); i++ {
			if (argv[i] == "-O" || argv[i] == "--output-document") && i+1 < len(argv) {
				p.recordWrittenPath(argv[i+1])
				i++
			}
		}
	}
}

func checkPrintfBuiltin(argv []string) string {
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			break
		}
		if a == "-v" {
			if i+1 >= len(argv) {
				return "printf -v missing variable name"
			}
			varName := argv[i+1]
			if idx := strings.IndexByte(varName, '['); idx >= 0 {
				varName = varName[:idx]
			}
			if isExecEnvVar(varName) {
				return fmt.Sprintf("printf -v modifies execution variable %s", varName)
			}
			i++
			continue
		}
		if strings.HasPrefix(a, "-v") {
			varName := strings.TrimPrefix(a, "-v")
			if idx := strings.IndexByte(varName, '['); idx >= 0 {
				varName = varName[:idx]
			}
			if isExecEnvVar(varName) {
				return fmt.Sprintf("printf -v modifies execution variable %s", varName)
			}
		}
	}
	return ""
}

func checkReadBuiltin(argv []string) string {
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			for _, name := range argv[i+1:] {
				if isExecEnvVar(name) {
					return fmt.Sprintf("read modifies execution variable %s", name)
				}
			}
			return ""
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			flags := a[1:]
			// Options taking an argument: -a, -d, -i, -n, -N, -p, -t, -u
			if flags == "a" && i+1 < len(argv) {
				if isExecEnvVar(argv[i+1]) {
					return fmt.Sprintf("read -a modifies execution variable %s", argv[i+1])
				}
				i++
				continue
			}
			if strings.ContainsAny(flags, "adinNptu") {
				last := flags[len(flags)-1]
				if strings.ContainsRune("adinNptu", rune(last)) && i+1 < len(argv) {
					if last == 'a' && isExecEnvVar(argv[i+1]) {
						return fmt.Sprintf("read -a modifies execution variable %s", argv[i+1])
					}
					i++
				}
			}
			continue
		}
		if isExecEnvVar(a) {
			return fmt.Sprintf("read modifies execution variable %s", a)
		}
	}
	return ""
}

func checkMapfileBuiltin(argv []string) string {
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			if i+1 < len(argv) && isExecEnvVar(argv[i+1]) {
				return fmt.Sprintf("%s modifies execution variable %s", argv[0], argv[i+1])
			}
			return ""
		}
		if strings.HasPrefix(a, "-") {
			if a == "-d" || a == "-n" || a == "-O" || a == "-s" || a == "-u" || a == "-C" || a == "-c" {
				i++
			}
			continue
		}
		if isExecEnvVar(a) {
			return fmt.Sprintf("%s modifies execution variable %s", argv[0], a)
		}
	}
	return ""
}

func (p *astExtractor) parseSubscript(wrapperName, script string) {
	if p.depth >= MaxRecursiveShellDepth {
		p.failOpaque(fmt.Sprintf("%s nested script exceeds recursion depth limit", wrapperName))
		return
	}
	sub := parseCommandDepth(script, p.depth+1)
	if sub.Opaque {
		p.failOpaque(fmt.Sprintf("%s: %s", wrapperName, sub.OpaqueReason))
		return
	}
	p.commands = append(p.commands, sub.Commands...)
}

// inspectScriptStringWrapper handles wrappers that execute a shell command
// string (`script -c`, `su -c`, `runuser -c`, `flock -c`, `watch`).
func (p *astExtractor) inspectScriptStringWrapper(prog string, argv []string, hasPipeOrStdin bool, unwrapDepth int) bool {
	switch prog {
	case "script":
		for i := 1; i < len(argv); i++ {
			a := argv[i]
			if a == "-c" || a == "--command" {
				if i+1 >= len(argv) {
					p.failOpaque("script -c missing command")
					return true
				}
				p.parseSubscript("script -c", argv[i+1])
				return true
			}
			if strings.HasPrefix(a, "--command=") {
				p.parseSubscript("script --command", strings.TrimPrefix(a, "--command="))
				return true
			}
		}
		p.failOpaque("interactive script wrapper is opaque")
		return true

	case "su":
		for i := 1; i < len(argv); i++ {
			a := argv[i]
			if a == "-c" || a == "--command" {
				if i+1 >= len(argv) {
					p.failOpaque("su -c missing command")
					return true
				}
				p.commands = append(p.commands, buildSimpleCommand(argv))
				p.parseSubscript("su -c", argv[i+1])
				return true
			}
			if strings.HasPrefix(a, "--command=") {
				p.commands = append(p.commands, buildSimpleCommand(argv))
				p.parseSubscript("su --command", strings.TrimPrefix(a, "--command="))
				return true
			}
		}
		p.failOpaque("su without static -c command is opaque")
		return true

	case "runuser":
		for i := 1; i < len(argv); i++ {
			a := argv[i]
			if a == "-c" || a == "--command" {
				if i+1 >= len(argv) {
					p.failOpaque("runuser -c missing command")
					return true
				}
				p.commands = append(p.commands, buildSimpleCommand(argv))
				p.parseSubscript("runuser -c", argv[i+1])
				return true
			}
			if strings.HasPrefix(a, "--command=") {
				p.commands = append(p.commands, buildSimpleCommand(argv))
				p.parseSubscript("runuser --command", strings.TrimPrefix(a, "--command="))
				return true
			}
			if a == "--" && i+1 < len(argv) {
				p.commands = append(p.commands, buildSimpleCommand(argv))
				p.inspectCommand(argv[i+1:], hasPipeOrStdin, unwrapDepth+1)
				return true
			}
		}
		p.failOpaque("runuser wrapper is opaque")
		return true

	case "watch":
		execMode := false
		i := 1
		for i < len(argv) {
			a := argv[i]
			if a == "--" {
				i++
				break
			}
			if a == "-x" || a == "--exec" {
				execMode = true
				i++
				continue
			}
			if a == "-n" || a == "--interval" {
				i += 2
				continue
			}
			if strings.HasPrefix(a, "-n") || strings.HasPrefix(a, "--interval=") {
				i++
				continue
			}
			if strings.HasPrefix(a, "-") {
				i++
				continue
			}
			break
		}
		if i >= len(argv) {
			p.failOpaque("watch with no inner command")
			return true
		}
		if execMode {
			p.inspectCommand(argv[i:], hasPipeOrStdin, unwrapDepth+1)
		} else {
			// Default watch passes the joined args to `sh -c`.
			p.parseSubscript("watch", strings.Join(argv[i:], " "))
		}
		return true

	case "flock":
		hasC := false
		i := 1
		for i < len(argv) {
			a := argv[i]
			if a == "--" {
				i++
				break
			}
			if a == "-c" || a == "--command" {
				hasC = true
				i++
				continue
			}
			if a == "-E" || a == "-w" || a == "--conflict-exit-code" || a == "--wait" || a == "--timeout" {
				i += 2
				continue
			}
			if strings.HasPrefix(a, "-") {
				if !strings.HasPrefix(a, "--") && strings.ContainsRune(a[1:], 'c') {
					hasC = true
				}
				i++
				continue
			}
			break
		}
		// Skip lockfile/fd positional arg.
		if i >= len(argv) {
			p.failOpaque("flock missing lockfile")
			return true
		}
		i++
		if i < len(argv) && (argv[i] == "-c" || argv[i] == "--command") {
			hasC = true
			i++
		}
		if i >= len(argv) {
			// fd-only flock without command (`flock 9`).
			return false
		}
		if hasC {
			p.parseSubscript("flock -c", argv[i])
		} else {
			p.inspectCommand(argv[i:], hasPipeOrStdin, unwrapDepth+1)
		}
		return true
	}
	return false
}

func unwrapWrapper(prog string, argv []string) (nextIdx int, keepOuter bool, unwrapped bool, opaqueReason string) {
	switch prog {
	case "command":
		i := 1
		for i < len(argv) {
			a := argv[i]
			if a == "--" {
				i++
				break
			}
			if a == "-p" {
				i++
				continue
			}
			if a == "-v" || a == "-V" {
				return 0, false, false, ""
			}
			if strings.HasPrefix(a, "-") {
				return 0, false, false, fmt.Sprintf("command wrapper with unsupported flag %q", a)
			}
			break
		}
		if i >= len(argv) {
			return 0, false, false, "command wrapper with no inner command"
		}
		return i, false, true, ""

	case "nohup", "setsid":
		i := 1
		for i < len(argv) {
			a := argv[i]
			if a == "--" {
				i++
				break
			}
			if prog == "setsid" && (a == "-c" || a == "-f" || a == "-w" || a == "--ctty" || a == "--fork" || a == "--wait") {
				i++
				continue
			}
			if strings.HasPrefix(a, "-") {
				return 0, false, false, fmt.Sprintf("%s with unsupported flag %q", prog, a)
			}
			break
		}
		if i >= len(argv) {
			return 0, false, false, fmt.Sprintf("%s with no inner command", prog)
		}
		return i, false, true, ""

	case "time":
		i := 1
		for i < len(argv) {
			if argv[i] == "--" {
				i++
				break
			}
			if argv[i] == "-p" || argv[i] == "-v" || argv[i] == "--verbose" {
				i++
				continue
			}
			if argv[i] == "-f" || argv[i] == "-o" || argv[i] == "--format" || argv[i] == "--output" {
				i += 2
				continue
			}
			if strings.HasPrefix(argv[i], "-") {
				return 0, false, false, fmt.Sprintf("time with unsupported flag %q", argv[i])
			}
			break
		}
		if i >= len(argv) {
			return 0, false, false, ""
		}
		return i, false, true, ""

	case "nice":
		i := 1
		for i < len(argv) {
			a := argv[i]
			if a == "--" {
				i++
				break
			}
			if a == "-n" || a == "--adjustment" {
				i += 2
				continue
			}
			if strings.HasPrefix(a, "--adjustment=") || (len(a) >= 2 && a[0] == '-' && (a[1] >= '0' && a[1] <= '9')) {
				i++
				continue
			}
			if strings.HasPrefix(a, "-") {
				return 0, false, false, fmt.Sprintf("nice with unsupported flag %q", a)
			}
			break
		}
		if i >= len(argv) {
			return 0, false, false, ""
		}
		return i, false, true, ""

	case "ionice":
		i := 1
		for i < len(argv) {
			a := argv[i]
			if a == "--" {
				i++
				break
			}
			if a == "-c" || a == "-n" || a == "--class" || a == "--classdata" {
				i += 2
				continue
			}
			if a == "-t" || a == "--ignore" || strings.HasPrefix(a, "-c") || strings.HasPrefix(a, "-n") {
				i++
				continue
			}
			if strings.HasPrefix(a, "-") {
				return 0, false, false, fmt.Sprintf("ionice with unsupported flag %q", a)
			}
			break
		}
		if i >= len(argv) {
			return 0, false, false, ""
		}
		return i, false, true, ""

	case "stdbuf":
		i := 1
		for i < len(argv) {
			a := argv[i]
			if a == "--" {
				i++
				break
			}
			if a == "-i" || a == "-o" || a == "-e" {
				i += 2
				continue
			}
			if strings.HasPrefix(a, "-i") || strings.HasPrefix(a, "-o") || strings.HasPrefix(a, "-e") ||
				strings.HasPrefix(a, "--input=") || strings.HasPrefix(a, "--output=") || strings.HasPrefix(a, "--error=") {
				i++
				continue
			}
			if strings.HasPrefix(a, "-") {
				return 0, false, false, fmt.Sprintf("stdbuf with unsupported flag %q", a)
			}
			break
		}
		if i >= len(argv) {
			return 0, false, false, "stdbuf with no inner command"
		}
		return i, false, true, ""

	case "timeout":
		i := 1
		for i < len(argv) {
			a := argv[i]
			if a == "--" {
				i++
				break
			}
			if a == "-k" || a == "-s" || a == "--kill-after" || a == "--signal" {
				i += 2
				continue
			}
			if a == "--preserve-status" || a == "--foreground" || a == "-v" || a == "--verbose" ||
				strings.HasPrefix(a, "--kill-after=") || strings.HasPrefix(a, "--signal=") {
				i++
				continue
			}
			if strings.HasPrefix(a, "-") {
				return 0, false, false, fmt.Sprintf("timeout with unsupported flag %q", a)
			}
			break
		}
		if i+1 >= len(argv) {
			return 0, false, false, "timeout with missing duration or inner command"
		}
		return i + 1, false, true, ""

	case "env":
		if len(argv) == 1 {
			return 0, false, false, ""
		}
		i := 1
		for i < len(argv) {
			a := argv[i]
			if a == "--" {
				i++
				break
			}
			if a == "-i" || a == "--ignore-environment" || a == "-0" || a == "--null" {
				i++
				continue
			}
			if a == "-u" || a == "--unset" {
				i += 2
				continue
			}
			if strings.HasPrefix(a, "--unset=") {
				i++
				continue
			}
			if strings.HasPrefix(a, "-") {
				return 0, false, false, fmt.Sprintf("env with unsupported flag %q", a)
			}
			if eq := strings.IndexByte(a, '='); eq > 0 {
				varName := a[:eq]
				if isExecEnvVar(varName) {
					return 0, false, false, fmt.Sprintf("env modifies execution variable %s", varName)
				}
				i++
				continue
			}
			break
		}
		if i >= len(argv) {
			return 0, false, false, ""
		}
		return i, false, true, ""

	case "sudo", "doas":
		i := 1
		for i < len(argv) {
			a := argv[i]
			if a == "--" {
				i++
				break
			}
			if a == "-u" || a == "-g" {
				i += 2
				continue
			}
			if a == "-n" || a == "-H" {
				i++
				continue
			}
			if strings.HasPrefix(a, "-") {
				return 0, false, false, fmt.Sprintf("%s with unsupported flag %q", prog, a)
			}
			break
		}
		if i >= len(argv) {
			return 0, false, false, fmt.Sprintf("%s with no inner command", prog)
		}
		return i, true, true, ""

	case "taskset":
		hasCPUList := false
		i := 1
		for i < len(argv) {
			a := argv[i]
			if a == "--" {
				i++
				break
			}
			if a == "-p" || a == "--pid" {
				return 0, false, false, ""
			}
			if a == "-c" || a == "--cpu-list" {
				hasCPUList = true
				i += 2
				continue
			}
			if strings.HasPrefix(a, "-c") || strings.HasPrefix(a, "--cpu-list=") {
				hasCPUList = true
				i++
				continue
			}
			if a == "-a" || a == "--all-tasks" {
				i++
				continue
			}
			if strings.HasPrefix(a, "-") {
				return 0, false, false, fmt.Sprintf("taskset with unsupported flag %q", a)
			}
			break
		}
		if !hasCPUList {
			// Skip <mask> positional argument.
			i++
		}
		if i >= len(argv) {
			return 0, false, false, "taskset with no inner command"
		}
		return i, false, true, ""

	case "prlimit":
		i := 1
		for i < len(argv) {
			a := argv[i]
			if a == "--" {
				i++
				break
			}
			if a == "-p" || a == "--pid" {
				return 0, false, false, ""
			}
			if strings.HasPrefix(a, "--") {
				if !strings.Contains(a, "=") && i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "-") {
					// e.g. `--nofile 1024`: ambiguous without `=`; fail opaque if unclear.
					return 0, false, false, fmt.Sprintf("prlimit flag %q without '=' is ambiguous", a)
				}
				i++
				continue
			}
			if strings.HasPrefix(a, "-") {
				if len(a) == 2 {
					i += 2
				} else {
					i++
				}
				continue
			}
			break
		}
		if i >= len(argv) {
			return 0, false, false, "prlimit with no inner command"
		}
		return i, false, true, ""

	case "setarch", "linux32", "linux64":
		i := 1
		for i < len(argv) {
			a := argv[i]
			if a == "--" {
				i++
				break
			}
			if strings.HasPrefix(a, "-") {
				i++
				continue
			}
			break
		}
		if prog == "setarch" {
			// Skip <arch> positional argument.
			i++
		}
		if i >= len(argv) {
			return 0, false, false, fmt.Sprintf("%s with no inner command", prog)
		}
		return i, false, true, ""

	case "strace", "ltrace":
		i := 1
		for i < len(argv) {
			a := argv[i]
			if a == "--" {
				i++
				break
			}
			if a == "-p" || a == "--attach" {
				return 0, false, false, ""
			}
			if a == "-E" || a == "--env" {
				if i+1 < len(argv) {
					ev := argv[i+1]
					if eq := strings.IndexByte(ev, '='); eq > 0 && isExecEnvVar(ev[:eq]) {
						return 0, false, false, fmt.Sprintf("%s -E modifies execution variable %s", prog, ev[:eq])
					}
				}
				i += 2
				continue
			}
			if a == "-e" || a == "-o" || a == "-s" || a == "-u" || a == "-P" || a == "-S" || a == "-I" {
				i += 2
				continue
			}
			if strings.HasPrefix(a, "-") {
				i++
				continue
			}
			break
		}
		if i >= len(argv) {
			return 0, false, false, fmt.Sprintf("%s with no inner command", prog)
		}
		return i, false, true, ""

	case "chrt":
		i := 1
		for i < len(argv) {
			a := argv[i]
			if a == "--" {
				i++
				break
			}
			if a == "-p" || a == "--pid" {
				return 0, false, false, ""
			}
			if strings.HasPrefix(a, "-") {
				i++
				continue
			}
			break
		}
		// Skip <priority> positional arg.
		i++
		if i >= len(argv) {
			return 0, false, false, "chrt with no inner command"
		}
		return i, false, true, ""

	case "unshare", "nsenter", "chroot":
		// Namespace/root-altering wrappers: only unwrap if `-- <cmd>` is explicit,
		// otherwise fail opaque so flags can't be confused with command tokens.
		for i := 1; i < len(argv); i++ {
			if argv[i] == "--" {
				next := i + 1
				if prog == "chroot" {
					next++ // skip NEWROOT
				}
				if next < len(argv) {
					return next, true, true, ""
				}
				return 0, false, false, fmt.Sprintf("%s with no inner command", prog)
			}
		}
		return 0, false, false, fmt.Sprintf("%s wrapper is opaque without explicit '--'", prog)
	}
	return 0, false, false, ""
}

func (p *astExtractor) inspectShellInterpreter(prog string, argv []string) {
	if len(argv) == 1 {
		p.failOpaque(fmt.Sprintf("interactive/stdin shell invocation %q", prog))
		return
	}

	hasCFlag := false
	i := 1
	for i < len(argv) {
		a := argv[i]
		if a == "--" {
			i++
			break
		}
		if a == "-" {
			i++
			break
		}
		if strings.HasPrefix(a, "--") {
			switch a {
			case "--command":
				hasCFlag = true
				i++
				continue
			case "--stdin":
				p.failOpaque(fmt.Sprintf("%s --stdin reads commands from stdin", prog))
				return
			case "--rcfile", "--init-file":
				p.failOpaque(fmt.Sprintf("%s %s loads external init script", prog, a))
				return
			case "--norc", "--noprofile", "--login", "--posix", "--restricted", "--verbose", "--debug", "--debugger", "--noediting", "--no-rc":
				i++
				continue
			default:
				p.failOpaque(fmt.Sprintf("%s with unsupported long option %q", prog, a))
				return
			}
		}
		if (strings.HasPrefix(a, "-") || strings.HasPrefix(a, "+")) && len(a) > 1 {
			isMinus := a[0] == '-'
			flags := a[1:]
			consumesNext := false
			for _, ch := range flags {
				switch ch {
				case 's':
					if isMinus {
						p.failOpaque(fmt.Sprintf("%s -s reads commands from stdin", prog))
						return
					}
				case 'c':
					if isMinus {
						hasCFlag = true
					}
				case 'o', 'O':
					consumesNext = true
				case 'a', 'b', 'e', 'f', 'h', 'i', 'k', 'l', 'm', 'n', 'p', 'r', 't', 'u', 'v', 'x', 'B', 'C', 'E', 'H', 'P', 'T':
					// Known POSIX/Bash short flags.
				default:
					p.failOpaque(fmt.Sprintf("%s with unsupported option %q", prog, a))
					return
				}
			}
			i++
			if consumesNext {
				if i >= len(argv) {
					p.failOpaque(fmt.Sprintf("%s %s missing option argument", prog, a))
					return
				}
				i++
			}
			continue
		}
		break
	}

	if hasCFlag {
		if i >= len(argv) {
			p.failOpaque(fmt.Sprintf("%s -c missing command argument", prog))
			return
		}
		p.parseSubscript(prog+" -c", argv[i])
		return
	}

	if i >= len(argv) {
		p.failOpaque(fmt.Sprintf("%s with no script argument reads from stdin", prog))
		return
	}
	if p.isWrittenPath(argv[i]) {
		p.failOpaque(fmt.Sprintf("%s runs script %q written earlier in the same script", prog, argv[i]))
		return
	}
	p.commands = append(p.commands, buildSimpleCommand(argv))
}

func isShellInterpreter(prog string) bool {
	switch prog {
	case "sh", "bash", "dash", "zsh", "ksh", "ash", "fish", "csh", "tcsh", "rbash", "rksh":
		return true
	default:
		return false
	}
}

func isCodeInterpreter(prog string) bool {
	switch prog {
	case "python", "python3", "python2", "node", "nodejs", "deno", "bun", "perl", "ruby", "php", "lua", "luajit":
		return true
	}
	if strings.HasPrefix(prog, "python3.") || strings.HasPrefix(prog, "python2.") {
		return true
	}
	return false
}

func checkInlineInterpreterEval(prog string, argv []string) string {
	hasOperand := false
	switch {
	case prog == "python" || prog == "python3" || prog == "python2" || strings.HasPrefix(prog, "python3.") || strings.HasPrefix(prog, "python2."):
		for i := 1; i < len(argv); i++ {
			a := argv[i]
			if a == "--" {
				if i+1 < len(argv) {
					hasOperand = true
				}
				break
			}
			if a == "-" {
				return fmt.Sprintf("stdin code execution (%s -)", prog)
			}
			if strings.HasPrefix(a, "--") {
				continue
			}
			if strings.HasPrefix(a, "-") && len(a) > 1 {
				// Inspect every flag letter in combined short options (e.g. -uc, -Bc, -Ic).
				flags := a[1:]
				for j, ch := range flags {
					if ch == 'c' {
						return fmt.Sprintf("inline code execution (%s %s)", prog, a)
					}
					if ch == 'm' {
						hasOperand = true
						if j == len(flags)-1 {
							i++
						}
						break
					}
					if ch == 'W' || ch == 'X' {
						if j == len(flags)-1 {
							i++
						}
						break
					}
				}
				continue
			}
			hasOperand = true
			break
		}
		if !hasOperand {
			return fmt.Sprintf("interactive/stdin %s invocation", prog)
		}

	case prog == "node" || prog == "nodejs" || prog == "bun" || prog == "deno":
		for i := 1; i < len(argv); i++ {
			a := argv[i]
			if a == "--" {
				if i+1 < len(argv) {
					hasOperand = true
				}
				break
			}
			if a == "-" {
				return fmt.Sprintf("stdin code execution (%s -)", prog)
			}
			if a == "--eval" || a == "--print" || strings.HasPrefix(a, "--eval=") || strings.HasPrefix(a, "--print=") {
				return fmt.Sprintf("inline code execution (%s %s)", prog, a)
			}
			if prog == "deno" && a == "eval" {
				return "inline code execution (deno eval)"
			}
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 1 {
				for _, ch := range a[1:] {
					if ch == 'e' || ch == 'p' {
						return fmt.Sprintf("inline code execution (%s %s)", prog, a)
					}
				}
				continue
			}
			if strings.HasPrefix(a, "--") {
				continue
			}
			hasOperand = true
			break
		}
		if !hasOperand {
			return fmt.Sprintf("interactive/stdin %s invocation", prog)
		}

	case prog == "perl":
		for i := 1; i < len(argv); i++ {
			a := argv[i]
			if a == "--" {
				if i+1 < len(argv) {
					hasOperand = true
				}
				break
			}
			if a == "-" {
				return "stdin code execution (perl -)"
			}
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 1 {
				for _, ch := range a[1:] {
					if ch == 'e' || ch == 'E' {
						return fmt.Sprintf("inline code execution (perl %s)", a)
					}
				}
				continue
			}
			if strings.HasPrefix(a, "--") {
				continue
			}
			hasOperand = true
			break
		}
		if !hasOperand {
			return "interactive/stdin perl invocation"
		}

	case prog == "ruby":
		for i := 1; i < len(argv); i++ {
			a := argv[i]
			if a == "--" {
				if i+1 < len(argv) {
					hasOperand = true
				}
				break
			}
			if a == "-" {
				return "stdin code execution (ruby -)"
			}
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 1 {
				for _, ch := range a[1:] {
					if ch == 'e' {
						return fmt.Sprintf("inline code execution (ruby %s)", a)
					}
				}
				continue
			}
			if strings.HasPrefix(a, "--") {
				continue
			}
			hasOperand = true
			break
		}
		if !hasOperand {
			return "interactive/stdin ruby invocation"
		}

	case prog == "php":
		for i := 1; i < len(argv); i++ {
			a := argv[i]
			if a == "--" {
				if i+1 < len(argv) {
					hasOperand = true
				}
				break
			}
			if a == "-" || a == "-a" || a == "--interactive" {
				return fmt.Sprintf("interactive/stdin php execution (%s)", a)
			}
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 1 {
				for _, ch := range a[1:] {
					if ch == 'r' || ch == 'R' || ch == 'B' || ch == 'E' || ch == 'F' {
						return fmt.Sprintf("inline code execution (php %s)", a)
					}
				}
				continue
			}
			if strings.HasPrefix(a, "--") {
				continue
			}
			hasOperand = true
			break
		}
		if !hasOperand {
			return "interactive/stdin php invocation"
		}

	case prog == "lua" || prog == "luajit":
		for i := 1; i < len(argv); i++ {
			a := argv[i]
			if a == "--" {
				if i+1 < len(argv) {
					hasOperand = true
				}
				break
			}
			if a == "-" {
				return fmt.Sprintf("stdin code execution (%s -)", prog)
			}
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 1 {
				for _, ch := range a[1:] {
					if ch == 'e' {
						return fmt.Sprintf("inline code execution (%s %s)", prog, a)
					}
				}
				continue
			}
			if strings.HasPrefix(a, "--") {
				continue
			}
			hasOperand = true
			break
		}
		if !hasOperand {
			return fmt.Sprintf("interactive/stdin %s invocation", prog)
		}
	}
	return ""
}

// checkSedCommand flags GNU sed `e` command/flag, `-f`/`--file`, and `w`/`W`/`r`/`R`
// file-write/read commands as opaque.
func checkSedCommand(argv []string) string {
	var scripts []string
	explicitExpr := false
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			if !explicitExpr && i+1 < len(argv) {
				scripts = append(scripts, argv[i+1])
			}
			break
		}
		if a == "-f" || a == "--file" || strings.HasPrefix(a, "--file=") {
			return "sed -f/--file reads external or stdin script"
		}
		if a == "-e" || a == "--expression" {
			explicitExpr = true
			if i+1 >= len(argv) {
				return "sed -e missing expression"
			}
			scripts = append(scripts, argv[i+1])
			i++
			continue
		}
		if strings.HasPrefix(a, "--expression=") {
			explicitExpr = true
			scripts = append(scripts, strings.TrimPrefix(a, "--expression="))
			continue
		}
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 1 {
			if strings.ContainsRune(a[1:], 'f') {
				return "sed -f reads external or stdin script"
			}
			if idx := strings.IndexByte(a[1:], 'e'); idx >= 0 {
				explicitExpr = true
				rest := a[1+idx+1:]
				if rest != "" {
					scripts = append(scripts, rest)
				} else if i+1 < len(argv) {
					scripts = append(scripts, argv[i+1])
					i++
				}
			}
			continue
		}
		if strings.HasPrefix(a, "--") {
			continue
		}
		if !explicitExpr {
			scripts = append(scripts, a)
			explicitExpr = true
		}
	}
	for _, sc := range scripts {
		if reason := inspectSedScript(sc); reason != "" {
			return reason
		}
	}
	return ""
}

func inspectSedScript(sc string) string {
	// Split into commands on newlines and semicolons (conservatively, ignoring
	// quotes so any embedded `e`/`w`/`W`/`r`/`R` is checked safely).
	for _, part := range strings.FieldsFunc(sc, func(r rune) bool { return r == '\n' || r == ';' }) {
		s := strings.TrimSpace(part)
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		// Strip optional address prefix (numbers, $, /regex/, ranges).
		body := stripSedAddress(s)
		if body == "" {
			continue
		}
		cmd := body[0]
		switch cmd {
		case 'e':
			return "sed 'e' executes shell commands"
		case 'w', 'W', 'r', 'R':
			return fmt.Sprintf("sed '%c' reads/writes files", cmd)
		case 's':
			// Check substitution flags after the 3rd delimiter (e.g. `s/a/b/e` or `s/a/b/w file`).
			if len(body) >= 4 {
				delim := body[1]
				delims := 0
				escaped := false
				for j := 2; j < len(body); j++ {
					if escaped {
						escaped = false
						continue
					}
					if body[j] == '\\' {
						escaped = true
						continue
					}
					if body[j] == delim {
						delims++
						if delims == 2 {
							flags := body[j+1:]
							if strings.ContainsAny(flags, "eEwW") {
								return "sed substitution uses 'e' or 'w' flag"
							}
							break
						}
					}
				}
			}
		}
	}
	return ""
}

func stripSedAddress(s string) string {
	i := 0
	for i < len(s) {
		switch {
		case s[i] == ' ' || s[i] == '\t' || s[i] == ',' || s[i] == '!' || s[i] == '$' || (s[i] >= '0' && s[i] <= '9'):
			i++
		case s[i] == '/':
			i++
			esc := false
			for i < len(s) {
				if esc {
					esc = false
					i++
					continue
				}
				if s[i] == '\\' {
					esc = true
					i++
					continue
				}
				if s[i] == '/' {
					i++
					break
				}
				i++
			}
		default:
			return s[i:]
		}
	}
	return ""
}

func isExecEnvVar(name string) bool {
	u := strings.ToUpper(strings.TrimSpace(name))
	switch u {
	case "PATH", "BASH_ENV", "ENV", "IFS", "PROMPT_COMMAND", "CDPATH",
		"SHELLOPTS", "BASHOPTS", "FPATH", "GLOBIGNORE", "ZDOTDIR",
		"PYTHONSTARTUP", "PYTHONPATH", "NODE_OPTIONS", "PERL5OPT", "RUBYOPT",
		"GIT_SSH_COMMAND", "GIT_EXEC_PATH", "EDITOR", "VISUAL", "PAGER", "PS4":
		return true
	}
	return strings.HasPrefix(u, "LD_") || strings.HasPrefix(u, "DYLD_") || strings.HasPrefix(u, "BASH_FUNC_")
}

func buildSimpleCommand(argv []string) SimpleCommand {
	raw := strings.Join(argv, " ")
	prog := filepath.Base(argv[0])
	base := raw
	if strings.Contains(argv[0], "/") && prog != "" && prog != "." && prog != "/" {
		copyArgv := append([]string(nil), argv...)
		copyArgv[0] = prog
		base = strings.Join(copyArgv, " ")
	}
	return SimpleCommand{
		Argv:     argv,
		Raw:      raw,
		Basename: base,
		Program:  prog,
	}
}

type wordCertainty struct {
	reason          string // non-empty => OPAQUE
	hasUnquotedGlob bool
}

// extractCertainWord enforces the static-certainty rule on a *syntax.Word:
// only static literals after quote removal are accepted. Any parameter/command/
// arithmetic/process substitution, $'...' ANSI-C quoting, $"..." locale quoting,
// unquoted brace expansion ({ or }), tilde with user (~user), or control byte
// fails opaque immediately.
func extractCertainWord(w *syntax.Word) (string, wordCertainty) {
	if w == nil || len(w.Parts) == 0 {
		return "", wordCertainty{reason: "empty word"}
	}
	var b strings.Builder
	var info wordCertainty
	for partIdx, part := range w.Parts {
		switch pt := part.(type) {
		case *syntax.Lit:
			if partIdx == 0 && hasTildeWithUser(pt.Value) {
				return "", wordCertainty{reason: "tilde expansion with username (~user)"}
			}
			s, hasGlob, hasBrace := unescapeUnquotedLit(pt.Value)
			if hasBrace {
				return "", wordCertainty{reason: "unquoted brace expansion {..}"}
			}
			if hasGlob {
				info.hasUnquotedGlob = true
			}
			b.WriteString(s)
		case *syntax.SglQuoted:
			if pt.Dollar {
				return "", wordCertainty{reason: "ANSI-C $'...' quoting"}
			}
			b.WriteString(pt.Value)
		case *syntax.DblQuoted:
			if pt.Dollar {
				return "", wordCertainty{reason: "locale $\"...\" quoting"}
			}
			for _, dp := range pt.Parts {
				lit, ok := dp.(*syntax.Lit)
				if !ok {
					return "", wordCertainty{reason: fmt.Sprintf("dynamic expansion %T inside double quotes", dp)}
				}
				b.WriteString(unescapeDblQuotedLit(lit.Value))
			}
		default:
			return "", wordCertainty{reason: fmt.Sprintf("dynamic word part %T", part)}
		}
	}
	return b.String(), info
}

func hasTildeWithUser(rawLit string) bool {
	if !strings.HasPrefix(rawLit, "~") || len(rawLit) == 1 {
		return false
	}
	// Bare `~/` or `~` is current user's home; `~root`, `~alice/foo`, `~+`, `~-` are opaque.
	return rawLit[1] != '/'
}

func unescapeUnquotedLit(s string) (val string, hasGlob bool, hasBrace bool) {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' {
			if i+1 < len(s) {
				i++
				if s[i] == '\n' {
					continue
				}
				b.WriteByte(s[i])
			} else {
				b.WriteByte('\\')
			}
			continue
		}
		if s[i] == '{' || s[i] == '}' {
			hasBrace = true
		}
		if s[i] == '*' || s[i] == '?' || s[i] == '[' || s[i] == ']' {
			hasGlob = true
		}
		b.WriteByte(s[i])
	}
	return b.String(), hasGlob, hasBrace
}

func unescapeDblQuotedLit(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			next := s[i+1]
			switch next {
			case '$', '`', '"', '\\':
				b.WriteByte(next)
				i++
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
