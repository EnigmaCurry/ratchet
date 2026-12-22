package bashgate

import (
	"bytes"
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
	// MaxRecursiveShellDepth bounds recursive parsing of static `sh -c '...'`.
	MaxRecursiveShellDepth = 2
	// MaxWrapperUnwrapDepth bounds transparent wrapper unwrapping (`env`, `nohup`, ...).
	MaxWrapperUnwrapDepth = 8
)

// RuleEngine implements Judge using mvdan.cc/sh/v3/syntax parsing, opacity
// detection, and ordered glob rule matching.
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
			// Comment-only or empty script: no executable simple command.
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

		for _, cmd := range parsed.Commands {
			ev := evaluateSimpleCommand(cmd, req.Policy.Rules, req.HumanStarted)
			evals = append(evals, ev)
			if ev.Action == ActionAsk {
				triggerCmds = append(triggerCmds, cmd)
				triggerRaw = append(triggerRaw, cmd.Raw)
				if firstAskReason == "" {
					firstAskReason = ev.Reason
				}
				if ev.MatchedRuleIndex >= 0 && (earliestAskIdx == -1 || ev.MatchedRuleIndex < earliestAskIdx) {
					earliestAskIdx = ev.MatchedRuleIndex
					earliestAskPattern = ev.MatchedRulePattern
				}
			}
		}

		if len(triggerCmds) > 0 {
			suggested := ProposeAllowPattern(triggerCmds[0])
			canAlways := suggested != ""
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
		// Fail closed on unknown mode.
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
	for i, rule := range rules {
		if matchesSimpleCommand(rule.Pattern, cmd) {
			if rule.Action == model.BashApprovalActionAllow {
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
// simple commands, flagging any unparseable or opaque construct.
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

type astExtractor struct {
	depth          int
	nodes          int
	opaque         bool
	opaqueReason   string
	commands       []SimpleCommand
	pipedStmts     map[*syntax.Stmt]bool
	stdinRedirStmt map[*syntax.Stmt]bool
	stmtForCmd     map[syntax.Command]*syntax.Stmt
}

func (p *astExtractor) failOpaque(reason string) {
	if !p.opaque {
		p.opaque = true
		p.opaqueReason = reason
	}
}

func (p *astExtractor) extract(file *syntax.File) {
	syntax.Walk(file, func(node syntax.Node) bool {
		if p.opaque || node == nil {
			return false
		}
		p.nodes++
		if p.nodes > MaxASTNodes {
			p.failOpaque(fmt.Sprintf("command exceeds %d AST node complexity limit", MaxASTNodes))
			return false
		}

		switch n := node.(type) {
		case *syntax.BinaryCmd:
			if n.Op == syntax.Pipe || n.Op == syntax.PipeAll {
				if n.Y != nil {
					p.pipedStmts[n.Y] = true
				}
			}
		case *syntax.Stmt:
			if n.Cmd != nil {
				p.stmtForCmd[n.Cmd] = n
			}
			for _, rd := range n.Redirs {
				if isStdinRedirectOp(rd.Op) {
					p.stdinRedirStmt[n] = true
				}
			}
		case *syntax.CmdSubst:
			p.failOpaque("command substitution $(...)")
			return false
		case *syntax.ProcSubst:
			p.failOpaque("process substitution <(...)/ >(...)")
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

func (p *astExtractor) checkRedirect(rd *syntax.Redirect) {
	if !isOutputRedirectOp(rd.Op) {
		return
	}
	if rd.Word == nil {
		p.failOpaque("output redirection with missing target")
		return
	}
	target, ok, hasGlob, _ := extractStaticWord(rd.Word)
	if !ok || hasGlob {
		p.failOpaque("output redirection to dynamic path")
		return
	}
	if target == "/dev/null" || target == "/dev/stdout" || target == "/dev/stderr" {
		return
	}
	if isSensitiveControlPath(target) {
		p.failOpaque(fmt.Sprintf("output redirection to shell or workspace control file %q", target))
	}
}

func isSensitiveControlPath(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return true
	}
	cleaned := path.Clean(s)
	// Strip leading ~/ for check.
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
		// Flag arguments in DeclClause appear as Assign with Name==nil and Value!=nil.
		if a.Name == nil {
			if a.Value != nil {
				val, ok, _, _ := extractStaticWord(a.Value)
				if !ok {
					p.failOpaque(fmt.Sprintf("%s with dynamic argument", variant))
					return
				}
				if strings.HasPrefix(val, "-") && (strings.ContainsAny(val, "fFn")) {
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
		argv = append(argv, renderNode(a))
	}
	p.commands = append(p.commands, buildSimpleCommand(argv, false))
}

func (p *astExtractor) checkCallExpr(ce *syntax.CallExpr) {
	for _, a := range ce.Assigns {
		if a.Name != nil && isExecEnvVar(a.Name.Value) {
			p.failOpaque(fmt.Sprintf("sets execution environment variable %s", a.Name.Value))
			return
		}
	}

	if len(ce.Args) == 0 {
		// Pure variable assignment (e.g. FOO=bar); execution env vars already checked above.
		return
	}

	// Verify argv[0] is purely static literal with no unquoted glob metacharacters.
	cmd0, ok, hasGlob, hasDollarQuote := extractStaticWord(ce.Args[0])
	if !ok {
		p.failOpaque("dynamic command name")
		return
	}
	if hasDollarQuote {
		p.failOpaque("ANSI-C $'...' quoting in command name")
		return
	}
	if hasGlob {
		p.failOpaque("glob metacharacter in command name")
		return
	}
	if strings.TrimSpace(cmd0) == "" {
		p.failOpaque("empty command name")
		return
	}

	argv := make([]string, 0, len(ce.Args))
	argStatic := make([]bool, 0, len(ce.Args))
	argv = append(argv, cmd0)
	argStatic = append(argStatic, true)
	hasDynArgs := false

	for _, w := range ce.Args[1:] {
		lit, staticOK, globInWord, _ := extractStaticWord(w)
		if staticOK && !globInWord {
			argv = append(argv, lit)
			argStatic = append(argStatic, true)
		} else {
			hasDynArgs = true
			argv = append(argv, renderNode(w))
			argStatic = append(argStatic, false)
		}
	}

	stmt := p.stmtForCmd[ce]
	hasPipeOrStdin := stmt != nil && (p.pipedStmts[stmt] || p.stdinRedirStmt[stmt])

	p.inspectCommand(argv, argStatic, hasDynArgs, hasPipeOrStdin, 0)
}

func (p *astExtractor) inspectCommand(argv []string, argStatic []bool, hasDynArgs, hasPipeOrStdin bool, unwrapDepth int) {
	if p.opaque || len(argv) == 0 {
		return
	}
	if unwrapDepth > MaxWrapperUnwrapDepth {
		p.failOpaque("command wrapper nesting exceeds limit")
		return
	}

	prog := filepath.Base(argv[0])

	// 1. Opaque shell meta-builtins.
	switch prog {
	case "eval", "source", ".", "trap", "alias", "enable", "bind", "shopt", "builtin", "fc", "hash", "compgen", "complete":
		p.failOpaque(fmt.Sprintf("opaque shell builtin %q", prog))
		return
	case "exec":
		// Unwrap simple `exec [--] <cmd> ...`, reject flags (-a/-c/-l) or bare exec.
		restIdx := 1
		if restIdx < len(argv) && argv[restIdx] == "--" {
			restIdx++
		}
		if restIdx >= len(argv) || strings.HasPrefix(argv[restIdx], "-") || !argStatic[restIdx] {
			p.failOpaque("opaque exec builtin")
			return
		}
		p.inspectCommand(argv[restIdx:], argStatic[restIdx:], hasDynArgs, hasPipeOrStdin, unwrapDepth+1)
		return
	}

	// 2. Busybox multi-call binary unwrapping.
	if prog == "busybox" && len(argv) >= 2 {
		if !argStatic[1] {
			p.failOpaque("busybox with dynamic applet name")
			return
		}
		p.inspectCommand(argv[1:], argStatic[1:], hasDynArgs, hasPipeOrStdin, unwrapDepth+1)
		return
	}

	// 3. Transparent wrapper / trampoline unwrapping.
	if unwrappedIdx, keepOuter, ok, opaqueReason := unwrapWrapper(prog, argv, argStatic); opaqueReason != "" {
		p.failOpaque(opaqueReason)
		return
	} else if ok {
		if keepOuter {
			p.commands = append(p.commands, buildSimpleCommand(argv, hasDynArgs))
		}
		if unwrappedIdx < len(argv) {
			if !argStatic[unwrappedIdx] {
				p.failOpaque(fmt.Sprintf("%s wrapping dynamic command", prog))
				return
			}
			p.inspectCommand(argv[unwrappedIdx:], argStatic[unwrappedIdx:], hasDynArgs, hasPipeOrStdin, unwrapDepth+1)
		}
		return
	}

	// 4. Shell interpreters (sh, bash, dash, zsh, ksh, ash, fish, csh, tcsh).
	if isShellInterpreter(prog) {
		if hasPipeOrStdin {
			p.failOpaque(fmt.Sprintf("piped or redirected stdin to shell interpreter %q", prog))
			return
		}
		p.inspectShellInterpreter(prog, argv, argStatic, hasDynArgs)
		return
	}

	// 5. Exec-capable tools (xargs, parallel, find -exec/-execdir/-ok/-okdir).
	if prog == "xargs" || prog == "parallel" {
		p.failOpaque(fmt.Sprintf("exec-capable tool %q", prog))
		return
	}
	if prog == "find" {
		for _, a := range argv[1:] {
			switch a {
			case "-exec", "-execdir", "-ok", "-okdir":
				p.failOpaque(fmt.Sprintf("find with %s executes arbitrary commands", a))
				return
			}
		}
	}

	// 6. Code interpreters with piped/heredoc stdin or inline eval flags.
	if isCodeInterpreter(prog) {
		if hasPipeOrStdin {
			p.failOpaque(fmt.Sprintf("piped or redirected stdin to interpreter %q", prog))
			return
		}
		if reason := checkInlineInterpreterEval(prog, argv); reason != "" {
			p.failOpaque(reason)
			return
		}
	}

	// 7. awk/gawk/mawk: allow benign field printing, flag system()/getline/pipe or dynamic script.
	if prog == "awk" || prog == "gawk" || prog == "mawk" || prog == "nawk" {
		if reason := checkAwkCommand(argv, argStatic); reason != "" {
			p.failOpaque(reason)
			return
		}
	}

	p.commands = append(p.commands, buildSimpleCommand(argv, hasDynArgs))
}

func unwrapWrapper(prog string, argv []string, argStatic []bool) (nextIdx int, keepOuter bool, unwrapped bool, opaqueReason string) {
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
				// Query-only (`command -v foo`), does not execute.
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
		if i < len(argv) && argv[i] == "--" {
			i++
		}
		if i >= len(argv) {
			return 0, false, false, fmt.Sprintf("%s with no inner command", prog)
		}
		if strings.HasPrefix(argv[i], "-") {
			return 0, false, false, fmt.Sprintf("%s with unsupported flag %q", prog, argv[i])
		}
		return i, false, true, ""

	case "time":
		i := 1
		for i < len(argv) {
			if argv[i] == "--" {
				i++
				break
			}
			if argv[i] == "-p" {
				i++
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
		// Skip the <duration> positional argument.
		if i+1 >= len(argv) {
			return 0, false, false, "timeout with missing duration or inner command"
		}
		return i + 1, false, true, ""

	case "env":
		if len(argv) == 1 {
			// Bare `env` just prints environment; evaluate as simple command.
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
				// Catches -S / --split-string and unknown flags.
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
			// Only flags/vars, no inner command.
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
		// Keep outer `sudo ...` too so both `ask: sudo *` and inner rules apply.
		return i, true, true, ""
	}
	return 0, false, false, ""
}

func (p *astExtractor) inspectShellInterpreter(prog string, argv []string, argStatic []bool, hasDynArgs bool) {
	if len(argv) == 1 {
		p.failOpaque(fmt.Sprintf("interactive/stdin shell invocation %q", prog))
		return
	}

	hasCFlag := false
	scriptIdx := -1
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			if hasCFlag {
				scriptIdx = i + 1
			}
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			if hasCFlag {
				scriptIdx = i
			}
			break
		}
		// Long flags.
		if strings.HasPrefix(a, "--") {
			if a == "--command" {
				hasCFlag = true
				scriptIdx = i + 1
				break
			}
			continue
		}
		// Short flags (possibly combined like -lc, -ec, -s).
		flags := a[1:]
		if strings.ContainsRune(flags, 's') {
			p.failOpaque(fmt.Sprintf("%s -s reads commands from stdin", prog))
			return
		}
		if strings.ContainsRune(flags, 'o') {
			// `-o pipefail` consumes the next argument.
			i++
			if strings.ContainsRune(flags, 'c') {
				hasCFlag = true
			}
			continue
		}
		if strings.ContainsRune(flags, 'c') {
			hasCFlag = true
			scriptIdx = i + 1
			break
		}
	}

	if hasCFlag {
		if scriptIdx < 0 || scriptIdx >= len(argv) {
			p.failOpaque(fmt.Sprintf("%s -c missing command argument", prog))
			return
		}
		if !argStatic[scriptIdx] {
			p.failOpaque(fmt.Sprintf("%s -c with dynamic/non-literal script", prog))
			return
		}
		if p.depth >= MaxRecursiveShellDepth {
			p.failOpaque("nested shell -c exceeds recursion depth limit")
			return
		}
		sub := parseCommandDepth(argv[scriptIdx], p.depth+1)
		if sub.Opaque {
			p.failOpaque(fmt.Sprintf("%s -c: %s", prog, sub.OpaqueReason))
			return
		}
		p.commands = append(p.commands, sub.Commands...)
		return
	}

	// Non--c invocation (e.g. `bash script.sh`): record as a simple command so
	// rules (and non-human unmatched-ask) apply.
	p.commands = append(p.commands, buildSimpleCommand(argv, hasDynArgs))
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
	switch {
	case prog == "python" || prog == "python3" || prog == "python2" || strings.HasPrefix(prog, "python3.") || strings.HasPrefix(prog, "python2."):
		for i := 1; i < len(argv); i++ {
			a := argv[i]
			if a == "--" {
				break
			}
			if a == "-c" || strings.HasPrefix(a, "-c") {
				return fmt.Sprintf("inline code execution (%s -c)", prog)
			}
			if a == "-" {
				return fmt.Sprintf("stdin code execution (%s -)", prog)
			}
		}
	case prog == "node" || prog == "nodejs" || prog == "bun" || prog == "deno":
		for i := 1; i < len(argv); i++ {
			a := argv[i]
			if a == "--" {
				break
			}
			if a == "-e" || a == "--eval" || a == "-p" || a == "--print" || strings.HasPrefix(a, "--eval=") || strings.HasPrefix(a, "--print=") {
				return fmt.Sprintf("inline code execution (%s %s)", prog, a)
			}
			if prog == "deno" && a == "eval" {
				return "inline code execution (deno eval)"
			}
		}
	case prog == "perl":
		for i := 1; i < len(argv); i++ {
			a := argv[i]
			if a == "--" {
				break
			}
			if a == "-e" || a == "-E" || strings.HasPrefix(a, "-e") || strings.HasPrefix(a, "-E") {
				return fmt.Sprintf("inline code execution (perl %s)", a)
			}
		}
	case prog == "ruby":
		for i := 1; i < len(argv); i++ {
			a := argv[i]
			if a == "--" {
				break
			}
			if a == "-e" || strings.HasPrefix(a, "-e") {
				return "inline code execution (ruby -e)"
			}
		}
	case prog == "php":
		for i := 1; i < len(argv); i++ {
			a := argv[i]
			if a == "--" {
				break
			}
			if a == "-r" || a == "-R" || a == "-B" || a == "-E" {
				return fmt.Sprintf("inline code execution (php %s)", a)
			}
		}
	case prog == "lua" || prog == "luajit":
		for i := 1; i < len(argv); i++ {
			a := argv[i]
			if a == "--" {
				break
			}
			if a == "-e" || strings.HasPrefix(a, "-e") {
				return fmt.Sprintf("inline code execution (%s -e)", prog)
			}
		}
	}
	return ""
}

func checkAwkCommand(argv []string, argStatic []bool) string {
	// Locate the awk program argument (after flags like -F, -v).
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		if a == "-f" || a == "--file" {
			return ""
		}
		if a == "-F" || a == "-v" {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		// First non-flag arg is the awk program text.
		if !argStatic[i] {
			return "awk with dynamic program argument"
		}
		lower := strings.ToLower(a)
		if strings.Contains(lower, "system") || strings.Contains(lower, "getline") || strings.Contains(a, "|") {
			return "awk program uses system/getline/pipe"
		}
		return ""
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

func buildSimpleCommand(argv []string, hasDynArgs bool) SimpleCommand {
	raw := strings.Join(argv, " ")
	prog := filepath.Base(argv[0])
	base := raw
	if strings.Contains(argv[0], "/") && prog != "" && prog != "." && prog != "/" {
		copyArgv := append([]string(nil), argv...)
		copyArgv[0] = prog
		base = strings.Join(copyArgv, " ")
	}
	return SimpleCommand{
		Argv:           argv,
		Raw:            raw,
		Basename:       base,
		Program:        prog,
		HasDynamicArgs: hasDynArgs,
	}
}

// extractStaticWord unquotes a *syntax.Word when it is purely static.
// It reports whether the word was static, whether an unquoted glob
// metacharacter appeared, and whether $'...' ANSI-C quoting was used.
func extractStaticWord(w *syntax.Word) (val string, staticOK bool, hasUnquotedGlob bool, hasDollarQuote bool) {
	if w == nil || len(w.Parts) == 0 {
		return "", false, false, false
	}
	var b strings.Builder
	for _, part := range w.Parts {
		switch pt := part.(type) {
		case *syntax.Lit:
			s, glob := unescapeUnquotedLit(pt.Value)
			if glob {
				hasUnquotedGlob = true
			}
			b.WriteString(s)
		case *syntax.SglQuoted:
			if pt.Dollar {
				hasDollarQuote = true
			}
			b.WriteString(pt.Value)
		case *syntax.DblQuoted:
			if pt.Dollar {
				return "", false, false, false
			}
			for _, dp := range pt.Parts {
				lit, ok := dp.(*syntax.Lit)
				if !ok {
					return "", false, false, false
				}
				b.WriteString(unescapeDblQuotedLit(lit.Value))
			}
		default:
			return "", false, false, false
		}
	}
	return b.String(), true, hasUnquotedGlob, hasDollarQuote
}

func unescapeUnquotedLit(s string) (string, bool) {
	var b strings.Builder
	b.Grow(len(s))
	hasGlob := false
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
		if s[i] == '*' || s[i] == '?' || s[i] == '[' || s[i] == ']' || s[i] == '{' || s[i] == '}' {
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

func renderNode(n syntax.Node) string {
	var buf bytes.Buffer
	_ = syntax.NewPrinter().Print(&buf, n)
	return buf.String()
}
