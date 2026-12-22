package bashgate

import (
	"fmt"
	"path/filepath"
	"strings"
)

// inspectCommand evaluates one parsed simple command (with recursive unwrapping
// of special-cased wrappers, fail-closed flag grammars for shells/interpreters/
// sed/awk/find, and same-script write-then-run checks).
func (p *astExtractor) inspectCommand(words []parsedWord, hasPipeOrStdin, hasDynamicHdoc bool, unwrapDepth int) {
	if p.opaque || len(words) == 0 {
		return
	}
	if unwrapDepth > MaxWrapperUnwrapDepth {
		p.failOpaque("command wrapper nesting exceeds the allowed depth")
		return
	}
	w0 := words[0]
	if w0.dynamic {
		p.failOpaque("uses a variable or substitution in the unwrapped command name")
		return
	}
	if strings.TrimSpace(w0.text) == "" {
		p.failOpaque("has an empty unwrapped command name")
		return
	}
	if w0.hasUnquotedGlob || strings.ContainsAny(w0.text, "*?[]") {
		p.failOpaque("uses a wildcard pattern in the command name")
		return
	}

	// Write-then-execute check: if argv[0] was written or linked earlier in this script.
	if p.isWrittenPath(w0.text) {
		p.failOpaque(fmt.Sprintf("executes file %q created earlier in the same script", w0.text))
		return
	}

	prog := filepath.Base(w0.text)

	if prog == "cd" {
		p.trackCd(words)
	}
	p.trackFileWritingCommand(prog, words)
	if p.opaque {
		return
	}

	// 1. Opaque shell meta-builtins & variable-mutation builtins.
	switch prog {
	case "eval", "source", ".", "trap", "alias", "enable", "bind", "shopt", "builtin", "fc", "hash", "compgen", "complete":
		p.failOpaque(fmt.Sprintf("uses opaque shell builtin %q", prog))
		return
	case "printf":
		if reason := checkPrintfBuiltin(words); reason != "" {
			p.failOpaque(reason)
			return
		}
	case "read":
		if reason := checkReadBuiltin(words); reason != "" {
			p.failOpaque(reason)
			return
		}
	case "mapfile", "readarray":
		if reason := checkMapfileBuiltin(words); reason != "" {
			p.failOpaque(reason)
			return
		}
	case "exec":
		restIdx := 1
		if restIdx < len(words) && !words[restIdx].dynamic && words[restIdx].text == "--" {
			restIdx++
		}
		if restIdx >= len(words) {
			p.failOpaque("uses exec without an explicit command")
			return
		}
		if words[restIdx].dynamic || strings.HasPrefix(words[restIdx].text, "-") {
			p.failOpaque(fmt.Sprintf("unrecognised option %q for exec", words[restIdx].text))
			return
		}
		p.inspectCommand(words[restIdx:], hasPipeOrStdin, hasDynamicHdoc, unwrapDepth+1)
		return
	}

	// 2. Pure-info flags (--version / --help / -V) on special-cased programs.
	if isPureInfoInvocation(prog, words) {
		p.emitCommand(words, hasDynamicHdoc)
		return
	}

	// 3. Multi-call binaries (`busybox`, `toybox`).
	if prog == "busybox" || prog == "toybox" {
		if len(words) < 2 {
			p.emitCommand(words, hasDynamicHdoc)
			return
		}
		if words[1].dynamic {
			p.failOpaque(fmt.Sprintf("uses a dynamic applet name for %s", prog))
			return
		}
		if strings.HasPrefix(words[1].text, "-") {
			if words[1].text == "--list" || words[1].text == "--list-full" || words[1].text == "--help" {
				p.emitCommand(words, hasDynamicHdoc)
				return
			}
			p.failOpaque(fmt.Sprintf("unrecognised option %q for %s", words[1].text, prog))
			return
		}
		p.inspectCommand(words[1:], hasPipeOrStdin, hasDynamicHdoc, unwrapDepth+1)
		return
	}

	// 4. Inline-script / hybrid wrappers (`script`, `su`, `runuser`, `watch`, `flock`).
	if handled := p.inspectScriptWrapper(prog, words, hasPipeOrStdin, hasDynamicHdoc, unwrapDepth); handled {
		return
	}

	// 5. Transparent exec wrappers (strict fail-closed flag grammars).
	if unwrappedIdx, keepOuter, ok, opaqueReason := p.unwrapWrapper(prog, words); opaqueReason != "" {
		p.failOpaque(opaqueReason)
		return
	} else if ok {
		if keepOuter {
			p.emitCommand(words, hasDynamicHdoc)
		}
		if unwrappedIdx < len(words) {
			p.inspectCommand(words[unwrappedIdx:], hasPipeOrStdin, hasDynamicHdoc, unwrapDepth+1)
		}
		return
	}

	// 6. Shell interpreters (`sh`, `bash`, `dash`, `zsh`, ...).
	if isShellInterpreter(prog) {
		if hasPipeOrStdin {
			p.failOpaque(fmt.Sprintf("pipes or redirects standard input into shell %q", prog))
			return
		}
		p.inspectShellInterpreter(prog, words, hasDynamicHdoc)
		return
	}

	// 7. Exec-capable tools (`git --exec-path`, `xargs`, `parallel`, `find`).
	if prog == "git" {
		for i := 1; i < len(words); i++ {
			if words[i].dynamic || !strings.HasPrefix(words[i].text, "-") {
				break
			}
			if strings.HasPrefix(words[i].text, "--exec-path=") {
				p.failOpaque("git --exec-path overrides where git locates subcommand executables")
				return
			}
		}
	}
	if prog == "xargs" || prog == "parallel" {
		p.failOpaque(fmt.Sprintf("uses %q which executes dynamic command arguments", prog))
		return
	}
	if prog == "find" {
		if reason := checkFindCommand(words); reason != "" {
			p.failOpaque(reason)
			return
		}
		p.emitCommand(words, hasDynamicHdoc)
		return
	}

	// 8. `awk` / `gawk` / `mawk` / `nawk` (Item C: literal safe one-liners allowed;
	// system/pipes/redirs/-f/--source/dynamic programs opaque).
	if prog == "awk" || prog == "gawk" || prog == "mawk" || prog == "nawk" {
		if reason := checkAwkCommand(prog, words); reason != "" {
			p.failOpaque(reason)
			return
		}
		p.emitCommand(words, hasDynamicHdoc)
		return
	}

	// 9. `sed` / `gsed` (Item B: strict full sed parser; anything unparsed or e/w/r/W/R opaque).
	if prog == "sed" || prog == "gsed" {
		if reason := checkSedCommand(prog, words); reason != "" {
			p.failOpaque(reason)
			return
		}
		p.emitCommand(words, hasDynamicHdoc)
		return
	}

	// 10. Code interpreters (`python*`, `node`, `bun`, `deno`, `perl`, `ruby`, `php`, `lua*`).
	if isCodeInterpreter(prog) {
		if hasPipeOrStdin {
			p.failOpaque(fmt.Sprintf("pipes or redirects standard input into interpreter %q", prog))
			return
		}
		if reason := p.checkCodeInterpreter(prog, words); reason != "" {
			p.failOpaque(reason)
			return
		}
		p.emitCommand(words, hasDynamicHdoc)
		return
	}

	p.emitCommand(words, hasDynamicHdoc)
}

func (p *astExtractor) emitCommand(words []parsedWord, hasDynamicHdoc bool) {
	sc := buildSimpleCommand(words)
	if hasDynamicHdoc && !sc.HasDynamicArgs {
		sc.HasDynamicArgs = true
		sc.Templates = [][]TmplAtom{buildWordTemplate(words)}
		if sc.Basename != "" {
			bw := append([]parsedWord(nil), words...)
			bw[0] = staticWord(sc.Program)
			sc.Templates = append(sc.Templates, buildWordTemplate(bw))
		}
	}
	p.commands = append(p.commands, sc)
}

func isPureInfoInvocation(prog string, words []parsedWord) bool {
	if len(words) != 2 || words[1].dynamic {
		return false
	}
	arg := words[1].text
	switch arg {
	case "--version", "-V", "--help", "-h":
		return true
	case "-v":
		switch prog {
		case "node", "nodejs", "bun", "deno", "perl", "ruby", "php", "lua", "luajit":
			return true
		}
		if strings.HasPrefix(prog, "lua5") {
			return true
		}
	case "-VV":
		return isPythonInterpreter(prog)
	}
	return false
}

// ---------------------------------------------------------------------------
// Variable-mutation builtins (`printf -v`, `read`, `mapfile`/`readarray`)
// ---------------------------------------------------------------------------

func checkPrintfBuiltin(words []parsedWord) string {
	for i := 1; i < len(words); i++ {
		a := words[i]
		if a.dynamic {
			continue
		}
		if a.text == "--" {
			return ""
		}
		if a.text == "-v" {
			if i+1 >= len(words) {
				return "printf -v is missing its target variable name"
			}
			if words[i+1].dynamic {
				return "printf -v targets a dynamic variable name"
			}
			target := strings.SplitN(words[i+1].text, "[", 2)[0]
			if isExecEnvVar(target) {
				return fmt.Sprintf("printf -v modifies execution-affecting variable %s", target)
			}
			i++
			continue
		}
		if strings.HasPrefix(a.text, "-v") && len(a.text) > 2 {
			target := strings.SplitN(a.text[2:], "[", 2)[0]
			if isExecEnvVar(target) {
				return fmt.Sprintf("printf -v modifies execution-affecting variable %s", target)
			}
			continue
		}
		if !strings.HasPrefix(a.text, "-") {
			return ""
		}
	}
	return ""
}

func checkReadBuiltin(words []parsedWord) string {
	i := 1
	for i < len(words) {
		a := words[i]
		if a.dynamic {
			return "read uses a dynamic option or target variable name"
		}
		if a.text == "--" {
			i++
			break
		}
		if !strings.HasPrefix(a.text, "-") || a.text == "-" {
			break
		}
		flags := a.text[1:]
		needsArg := false
		for j := 0; j < len(flags); j++ {
			switch flags[j] {
			case 'a', 'd', 'i', 'n', 'N', 'p', 't', 'u':
				if j+1 < len(flags) {
					if flags[j] == 'a' {
						target := flags[j+1:]
						if isExecEnvVar(target) {
							return fmt.Sprintf("read -a modifies execution-affecting variable %s", target)
						}
					}
					j = len(flags)
				} else {
					if flags[j] == 'a' && i+1 < len(words) {
						if words[i+1].dynamic {
							return "read -a targets a dynamic variable name"
						}
						if isExecEnvVar(words[i+1].text) {
							return fmt.Sprintf("read -a modifies execution-affecting variable %s", words[i+1].text)
						}
					}
					needsArg = true
				}
			}
		}
		i++
		if needsArg && i < len(words) {
			i++
		}
	}
	for ; i < len(words); i++ {
		if words[i].dynamic {
			return "read targets a dynamic variable name"
		}
		target := strings.SplitN(words[i].text, "[", 2)[0]
		if isExecEnvVar(target) {
			return fmt.Sprintf("read modifies execution-affecting variable %s", target)
		}
	}
	return ""
}

func checkMapfileBuiltin(words []parsedWord) string {
	i := 1
	for i < len(words) {
		a := words[i]
		if a.dynamic {
			return "mapfile uses a dynamic option or target variable name"
		}
		if a.text == "--" {
			i++
			break
		}
		if !strings.HasPrefix(a.text, "-") {
			break
		}
		switch a.text {
		case "-d", "-n", "-O", "-s", "-u", "-C", "-c":
			i += 2
		default:
			i++
		}
	}
	for ; i < len(words); i++ {
		if words[i].dynamic {
			return "mapfile targets a dynamic variable name"
		}
		if isExecEnvVar(words[i].text) {
			return fmt.Sprintf("mapfile modifies execution-affecting variable %s", words[i].text)
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Inline-script & hybrid wrappers (`script`, `su`, `runuser`, `watch`, `flock`)
// ---------------------------------------------------------------------------

func (p *astExtractor) inspectScriptWrapper(prog string, words []parsedWord, hasPipeOrStdin, hasDynamicHdoc bool, unwrapDepth int) bool {
	switch prog {
	case "script":
		return p.inspectScriptCmd(words)
	case "su", "runuser":
		return p.inspectSuRunuser(prog, words, hasPipeOrStdin, hasDynamicHdoc, unwrapDepth)
	case "watch":
		return p.inspectWatchCmd(words, hasPipeOrStdin, hasDynamicHdoc, unwrapDepth)
	case "flock":
		return p.inspectFlockCmd(words, hasPipeOrStdin, hasDynamicHdoc, unwrapDepth)
	default:
		return false
	}
}

func (p *astExtractor) parseNestedInlineScript(wrapperName, script string) {
	if p.depth >= MaxRecursiveShellDepth {
		p.failOpaque(fmt.Sprintf("nested inline command in %s exceeds depth %d", wrapperName, MaxRecursiveShellDepth))
		return
	}
	sub := parseCommandDepth(script, p.depth+1)
	if sub.Opaque {
		p.failOpaque(fmt.Sprintf("%s inline command: %s", wrapperName, sub.OpaqueReason))
		return
	}
	p.commands = append(p.commands, sub.Commands...)
}

func (p *astExtractor) inspectScriptCmd(words []parsedWord) bool {
	var cmdScripts []string
	i := 1
	for i < len(words) {
		w := words[i]
		if w.dynamic {
			p.failOpaque("uses a dynamic option or command argument for script")
			return true
		}
		a := w.text
		if a == "--" {
			i++
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			// Positional typescript filename (record written file).
			if p.checkSensitiveDest(a) {
				return true
			}
			i++
			continue
		}
		switch {
		case a == "-c" || a == "--command":
			if i+1 >= len(words) || words[i+1].dynamic {
				p.failOpaque("script -c is missing a static command string")
				return true
			}
			cmdScripts = append(cmdScripts, words[i+1].text)
			i += 2
		case strings.HasPrefix(a, "--command="):
			cmdScripts = append(cmdScripts, strings.TrimPrefix(a, "--command="))
			i++
		case a == "-a" || a == "--append" || a == "-e" || a == "--return" ||
			a == "-f" || a == "--flush" || a == "-q" || a == "--quiet" ||
			a == "--force":
			i++
		case a == "-t" || a == "-T" || a == "-I" || a == "-O" || a == "-B" || a == "-E" ||
			a == "--log-in" || a == "--log-out" || a == "--log-io" || a == "--log-timing" || a == "--echo":
			if i+1 >= len(words) || words[i+1].dynamic {
				p.failOpaque(fmt.Sprintf("script option %q requires a static argument", a))
				return true
			}
			if a != "-E" && a != "--echo" && p.checkSensitiveDest(words[i+1].text) {
				return true
			}
			i += 2
		case strings.HasPrefix(a, "--timing=") || strings.HasPrefix(a, "--log-in=") ||
			strings.HasPrefix(a, "--log-out=") || strings.HasPrefix(a, "--log-io=") ||
			strings.HasPrefix(a, "--log-timing="):
			dst := a[strings.IndexByte(a, '=')+1:]
			if dst != "" && p.checkSensitiveDest(dst) {
				return true
			}
			i++
		case strings.HasPrefix(a, "--echo="):
			i++
		case strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 2:
			// Combined short flags: only allow safe zero-arg letters (`a`, `e`, `f`, `q`)
			// optionally ending in `c` (followed by command arg).
			flags := a[1:]
			for k := 0; k < len(flags); k++ {
				ch := flags[k]
				switch ch {
				case 'a', 'e', 'f', 'q':
					continue
				case 'c':
					if k+1 < len(flags) {
						cmdScripts = append(cmdScripts, flags[k+1:])
						k = len(flags)
					} else {
						if i+1 >= len(words) || words[i+1].dynamic {
							p.failOpaque("script -c is missing a static command string")
							return true
						}
						cmdScripts = append(cmdScripts, words[i+1].text)
						i++
					}
				default:
					p.failOpaque(fmt.Sprintf("unrecognised option %q for script", a))
					return true
				}
			}
			i++
		default:
			p.failOpaque(fmt.Sprintf("unrecognised option %q for script", a))
			return true
		}
	}
	// Remaining args after `--` are typescript paths.
	for ; i < len(words); i++ {
		if !words[i].dynamic && p.checkSensitiveDest(words[i].text) {
			return true
		}
	}
	if len(cmdScripts) == 0 {
		p.failOpaque("interactive script session without an explicit -c command")
		return true
	}
	if len(cmdScripts) > 1 {
		p.failOpaque("repeated -c option for script")
		return true
	}
	p.parseNestedInlineScript("script", cmdScripts[0])
	return true
}

func (p *astExtractor) inspectSuRunuser(prog string, words []parsedWord, hasPipeOrStdin, hasDynamicHdoc bool, unwrapDepth int) bool {
	p.emitCommand(words, hasDynamicHdoc)
	var cmdScripts []string
	i := 1
	doubleDash := false
	for i < len(words) {
		w := words[i]
		if w.dynamic {
			p.failOpaque(fmt.Sprintf("uses a dynamic option for %s", prog))
			return true
		}
		a := w.text
		if a == "--" {
			doubleDash = true
			i++
			break
		}
		if a == "-" {
			i++
			continue
		}
		if !strings.HasPrefix(a, "-") {
			// Username positional; keep scanning because su/runuser accepts options after username.
			i++
			continue
		}
		switch {
		case a == "-c" || a == "--command":
			if i+1 >= len(words) || words[i+1].dynamic {
				p.failOpaque(fmt.Sprintf("%s -c is missing a static command string", prog))
				return true
			}
			cmdScripts = append(cmdScripts, words[i+1].text)
			i += 2
		case strings.HasPrefix(a, "--command="):
			cmdScripts = append(cmdScripts, strings.TrimPrefix(a, "--command="))
			i++
		case a == "-l" || a == "--login" || a == "-m" || a == "-p" || a == "--preserve-environment" || a == "-P" || a == "--pty":
			i++
		case a == "-u" || a == "--user" || a == "-g" || a == "--group" || a == "-G" || a == "--supp-group":
			if i+1 >= len(words) || words[i+1].dynamic {
				p.failOpaque(fmt.Sprintf("%s option %q requires a static argument", prog, a))
				return true
			}
			i += 2
		case strings.HasPrefix(a, "--user=") || strings.HasPrefix(a, "--group=") || strings.HasPrefix(a, "--supp-group="):
			i++
		default:
			p.failOpaque(fmt.Sprintf("unrecognised option %q for %s", a, prog))
			return true
		}
	}
	if len(cmdScripts) > 1 {
		p.failOpaque(fmt.Sprintf("repeated -c option for %s", prog))
		return true
	}
	if len(cmdScripts) == 1 {
		if doubleDash && i < len(words) {
			p.failOpaque(fmt.Sprintf("ambiguous -c and positional command for %s", prog))
			return true
		}
		p.parseNestedInlineScript(prog, cmdScripts[0])
		return true
	}
	if doubleDash && i < len(words) {
		p.inspectCommand(words[i:], hasPipeOrStdin, hasDynamicHdoc, unwrapDepth+1)
		return true
	}
	p.failOpaque(fmt.Sprintf("interactive %s session without an explicit command", prog))
	return true
}

func (p *astExtractor) inspectWatchCmd(words []parsedWord, hasPipeOrStdin, hasDynamicHdoc bool, unwrapDepth int) bool {
	execDirect := false
	i := 1
	for i < len(words) {
		w := words[i]
		if w.dynamic {
			p.failOpaque("uses a dynamic option for watch")
			return true
		}
		a := w.text
		if a == "--" {
			i++
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			break
		}
		switch {
		case a == "-x" || a == "--exec":
			execDirect = true
			i++
		case a == "-b" || a == "--beep" || a == "-c" || a == "--color" ||
			a == "-d" || a == "--differences" || a == "-e" || a == "--errexit" ||
			a == "-g" || a == "--chgexit" || a == "-p" || a == "--precise" ||
			a == "-q" || a == "-t" || a == "--no-title" || a == "-w" || a == "--no-wrap":
			i++
		case a == "-n" || a == "--interval":
			if i+1 >= len(words) || words[i+1].dynamic {
				p.failOpaque("watch -n requires a static interval")
				return true
			}
			i += 2
		case strings.HasPrefix(a, "--interval=") || strings.HasPrefix(a, "--differences=") || strings.HasPrefix(a, "-n"):
			i++
		default:
			p.failOpaque(fmt.Sprintf("unrecognised option %q for watch", a))
			return true
		}
	}
	if i >= len(words) {
		p.failOpaque("watch is missing an inner command")
		return true
	}
	if execDirect {
		p.inspectCommand(words[i:], hasPipeOrStdin, hasDynamicHdoc, unwrapDepth+1)
		return true
	}
	// Without -x, watch joins remaining arguments with spaces and runs them via sh -c.
	parts := make([]string, 0, len(words)-i)
	for _, w := range words[i:] {
		if w.dynamic {
			p.failOpaque("watch runs a dynamic shell command string")
			return true
		}
		parts = append(parts, w.text)
	}
	p.parseNestedInlineScript("watch", strings.Join(parts, " "))
	return true
}

func (p *astExtractor) inspectFlockCmd(words []parsedWord, hasPipeOrStdin, hasDynamicHdoc bool, unwrapDepth int) bool {
	var cmdScripts []string
	i := 1
	seenLockArg := false
	for i < len(words) {
		w := words[i]
		if w.dynamic {
			p.failOpaque("uses a dynamic option or lock target for flock")
			return true
		}
		a := w.text
		if a == "--" {
			i++
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			if !seenLockArg {
				seenLockArg = true
				i++
				continue
			}
			break
		}
		if seenLockArg {
			// Flag after lockfile (e.g. `flock /tmp/l -c ...` or GNU getopt permutation).
			if a == "-c" || a == "--command" {
				if i+1 >= len(words) || words[i+1].dynamic {
					p.failOpaque("flock -c requires a static command string")
					return true
				}
				cmdScripts = append(cmdScripts, words[i+1].text)
				i += 2
				continue
			}
			if strings.HasPrefix(a, "--command=") {
				cmdScripts = append(cmdScripts, strings.TrimPrefix(a, "--command="))
				i++
				continue
			}
			p.failOpaque(fmt.Sprintf("unexpected option %q after lockfile for flock", a))
			return true
		}
		switch {
		case a == "-s" || a == "--shared" || a == "-x" || a == "-e" || a == "--exclusive" ||
			a == "-n" || a == "--nonblock" || a == "--nb" || a == "-u" || a == "--unlock" ||
			a == "-o" || a == "--close" || a == "-F" || a == "--no-fork":
			i++
		case a == "-w" || a == "--timeout" || a == "--wait" || a == "-E" || a == "--conflict-exit-code":
			if i+1 >= len(words) || words[i+1].dynamic {
				p.failOpaque(fmt.Sprintf("flock option %q requires a static argument", a))
				return true
			}
			i += 2
		case strings.HasPrefix(a, "--timeout=") || strings.HasPrefix(a, "--wait=") || strings.HasPrefix(a, "--conflict-exit-code="):
			i++
		case a == "-c" || a == "--command":
			if i+1 >= len(words) || words[i+1].dynamic {
				p.failOpaque("flock -c requires a static command string")
				return true
			}
			cmdScripts = append(cmdScripts, words[i+1].text)
			i += 2
		case strings.HasPrefix(a, "--command="):
			cmdScripts = append(cmdScripts, strings.TrimPrefix(a, "--command="))
			i++
		default:
			p.failOpaque(fmt.Sprintf("unrecognised option %q for flock", a))
			return true
		}
	}
	if len(cmdScripts) > 1 {
		p.failOpaque("repeated -c option for flock")
		return true
	}
	if len(cmdScripts) == 1 {
		p.parseNestedInlineScript("flock", cmdScripts[0])
		return true
	}
	if !seenLockArg {
		if i < len(words) {
			// `--` preceded lockfile
			seenLockArg = true
			i++
		}
	}
	if i >= len(words) {
		p.emitCommand(words, hasDynamicHdoc)
		return true
	}
	if !words[i].dynamic && strings.HasPrefix(words[i].text, "-") {
		p.failOpaque(fmt.Sprintf("unexpected option %q after lockfile for flock", words[i].text))
		return true
	}
	p.inspectCommand(words[i:], hasPipeOrStdin, hasDynamicHdoc, unwrapDepth+1)
	return true
}

// ---------------------------------------------------------------------------
// Transparent exec wrappers (strict fail-closed flag grammars — Item B)
// ---------------------------------------------------------------------------

func (p *astExtractor) unwrapWrapper(prog string, words []parsedWord) (nextIdx int, keepOuter bool, ok bool, opaqueReason string) {
	switch prog {
	case "nohup":
		i := 1
		if i < len(words) && !words[i].dynamic && words[i].text == "--" {
			i++
		}
		if i >= len(words) {
			return 0, false, false, "nohup is missing an inner command"
		}
		if !words[i].dynamic && strings.HasPrefix(words[i].text, "-") {
			return 0, false, false, fmt.Sprintf("unrecognised option %q for nohup", words[i].text)
		}
		return i, false, true, ""

	case "command":
		i := 1
		for i < len(words) {
			w := words[i]
			if w.dynamic {
				return 0, false, false, "uses a dynamic option for command"
			}
			if w.text == "--" {
				i++
				break
			}
			if w.text == "-v" || w.text == "-V" {
				// Query-only, does not execute the target.
				return 0, false, false, ""
			}
			if w.text == "-p" {
				i++
				continue
			}
			if strings.HasPrefix(w.text, "-") {
				return 0, false, false, fmt.Sprintf("unrecognised option %q for command", w.text)
			}
			break
		}
		if i >= len(words) {
			return 0, false, false, ""
		}
		return i, false, true, ""

	case "env":
		i := 1
		for i < len(words) {
			w := words[i]
			if w.dynamic {
				return 0, false, false, "uses a dynamic option or variable assignment for env"
			}
			a := w.text
			if a == "--" {
				i++
				break
			}
			if a == "-" || a == "-i" || a == "--ignore-environment" || a == "-0" || a == "--null" || a == "-v" || a == "--debug" {
				i++
				continue
			}
			if a == "-u" || a == "--unset" || a == "-C" || a == "--chdir" {
				if i+1 >= len(words) || words[i+1].dynamic {
					return 0, false, false, fmt.Sprintf("env option %q requires a static argument", a)
				}
				i += 2
				continue
			}
			if strings.HasPrefix(a, "--unset=") || strings.HasPrefix(a, "--chdir=") {
				i++
				continue
			}
			if a == "-S" || strings.HasPrefix(a, "-S") || a == "--split-string" || strings.HasPrefix(a, "--split-string=") {
				return 0, false, false, "env -S splits a string into an opaque command"
			}
			if strings.HasPrefix(a, "-") {
				return 0, false, false, fmt.Sprintf("unrecognised option %q for env", a)
			}
			if eq := strings.IndexByte(a, '='); eq > 0 {
				varName := a[:eq]
				if isExecEnvVar(varName) {
					return 0, false, false, fmt.Sprintf("env modifies execution-affecting variable %s", varName)
				}
				i++
				continue
			}
			break
		}
		if i >= len(words) {
			return 0, false, false, ""
		}
		return i, false, true, ""

	case "nice":
		i := 1
		for i < len(words) {
			w := words[i]
			if w.dynamic {
				return 0, false, false, "uses a dynamic option for nice"
			}
			a := w.text
			if a == "--" {
				i++
				break
			}
			if a == "-n" || a == "--adjustment" {
				if i+1 >= len(words) || words[i+1].dynamic {
					return 0, false, false, "nice -n requires a static priority"
				}
				i += 2
				continue
			}
			if strings.HasPrefix(a, "--adjustment=") || (strings.HasPrefix(a, "-n") && len(a) > 2) || isSignedIntFlag(a) {
				i++
				continue
			}
			if strings.HasPrefix(a, "-") {
				return 0, false, false, fmt.Sprintf("unrecognised option %q for nice", a)
			}
			break
		}
		if i >= len(words) {
			return 0, false, false, ""
		}
		return i, false, true, ""

	case "ionice":
		i := 1
		for i < len(words) {
			w := words[i]
			if w.dynamic {
				return 0, false, false, "uses a dynamic option for ionice"
			}
			a := w.text
			if a == "--" {
				i++
				break
			}
			if a == "-t" || a == "--ignore" {
				i++
				continue
			}
			if a == "-c" || a == "--class" || a == "-n" || a == "--classdata" {
				if i+1 >= len(words) || words[i+1].dynamic {
					return 0, false, false, fmt.Sprintf("ionice option %q requires a static argument", a)
				}
				i += 2
				continue
			}
			if strings.HasPrefix(a, "--class=") || strings.HasPrefix(a, "--classdata=") ||
				(strings.HasPrefix(a, "-c") && len(a) > 2) || (strings.HasPrefix(a, "-n") && len(a) > 2) {
				i++
				continue
			}
			if strings.HasPrefix(a, "-") {
				return 0, false, false, fmt.Sprintf("unrecognised option %q for ionice", a)
			}
			break
		}
		if i >= len(words) {
			return 0, false, false, ""
		}
		return i, false, true, ""

	case "stdbuf":
		i := 1
		for i < len(words) {
			w := words[i]
			if w.dynamic {
				return 0, false, false, "uses a dynamic option for stdbuf"
			}
			a := w.text
			if a == "--" {
				i++
				break
			}
			if a == "-i" || a == "-o" || a == "-e" || a == "--input" || a == "--output" || a == "--error" {
				if i+1 >= len(words) || words[i+1].dynamic {
					return 0, false, false, fmt.Sprintf("stdbuf option %q requires a static argument", a)
				}
				i += 2
				continue
			}
			if strings.HasPrefix(a, "--input=") || strings.HasPrefix(a, "--output=") || strings.HasPrefix(a, "--error=") ||
				((strings.HasPrefix(a, "-i") || strings.HasPrefix(a, "-o") || strings.HasPrefix(a, "-e")) && len(a) > 2) {
				i++
				continue
			}
			if strings.HasPrefix(a, "-") {
				return 0, false, false, fmt.Sprintf("unrecognised option %q for stdbuf", a)
			}
			break
		}
		if i >= len(words) {
			return 0, false, false, "stdbuf is missing an inner command"
		}
		return i, false, true, ""

	case "timeout":
		i := 1
		for i < len(words) {
			w := words[i]
			if w.dynamic {
				return 0, false, false, "uses a dynamic option for timeout"
			}
			a := w.text
			if a == "--" {
				i++
				break
			}
			if a == "--preserve-status" || a == "--foreground" || a == "-v" || a == "--verbose" {
				i++
				continue
			}
			if a == "-k" || a == "--kill-after" || a == "-s" || a == "--signal" {
				if i+1 >= len(words) || words[i+1].dynamic {
					return 0, false, false, fmt.Sprintf("timeout option %q requires a static argument", a)
				}
				i += 2
				continue
			}
			if strings.HasPrefix(a, "--kill-after=") || strings.HasPrefix(a, "--signal=") ||
				((strings.HasPrefix(a, "-k") || strings.HasPrefix(a, "-s")) && len(a) > 2) {
				i++
				continue
			}
			if strings.HasPrefix(a, "-") {
				return 0, false, false, fmt.Sprintf("unrecognised option %q for timeout", a)
			}
			break
		}
		// Consume duration positional.
		if i >= len(words) || words[i].dynamic {
			return 0, false, false, "timeout is missing a static duration"
		}
		i++
		if i >= len(words) {
			return 0, false, false, "timeout is missing an inner command"
		}
		if !words[i].dynamic && strings.HasPrefix(words[i].text, "-") {
			return 0, false, false, fmt.Sprintf("unexpected option %q after duration for timeout", words[i].text)
		}
		return i, false, true, ""

	case "setsid":
		i := 1
		for i < len(words) {
			w := words[i]
			if w.dynamic {
				return 0, false, false, "uses a dynamic option for setsid"
			}
			a := w.text
			if a == "--" {
				i++
				break
			}
			if a == "-c" || a == "--ctty" || a == "-f" || a == "--fork" || a == "-w" || a == "--wait" {
				i++
				continue
			}
			if strings.HasPrefix(a, "-") {
				return 0, false, false, fmt.Sprintf("unrecognised option %q for setsid", a)
			}
			break
		}
		if i >= len(words) {
			return 0, false, false, "setsid is missing an inner command"
		}
		return i, false, true, ""

	case "time":
		i := 1
		for i < len(words) {
			w := words[i]
			if w.dynamic {
				return 0, false, false, "uses a dynamic option for time"
			}
			a := w.text
			if a == "--" {
				i++
				break
			}
			if a == "-p" || a == "-v" || a == "--verbose" || a == "-a" || a == "--append" || a == "-q" || a == "--quiet" {
				i++
				continue
			}
			if a == "-f" || a == "--format" {
				if i+1 >= len(words) || words[i+1].dynamic {
					return 0, false, false, "time -f requires a static format string"
				}
				i += 2
				continue
			}
			if a == "-o" || a == "--output" {
				if i+1 >= len(words) || words[i+1].dynamic {
					return 0, false, false, "time -o requires a static output path"
				}
				if p.checkSensitiveDest(words[i+1].text) {
					return 0, false, false, p.opaqueReason
				}
				i += 2
				continue
			}
			if strings.HasPrefix(a, "--format=") {
				i++
				continue
			}
			if strings.HasPrefix(a, "--output=") {
				if p.checkSensitiveDest(strings.TrimPrefix(a, "--output=")) {
					return 0, false, false, p.opaqueReason
				}
				i++
				continue
			}
			if strings.HasPrefix(a, "-") {
				return 0, false, false, fmt.Sprintf("unrecognised option %q for time", a)
			}
			break
		}
		if i >= len(words) {
			return 0, false, false, ""
		}
		return i, false, true, ""

	case "sudo":
		i := 1
		interactive := false
		for i < len(words) {
			w := words[i]
			if w.dynamic {
				return 0, false, false, "uses a dynamic option for sudo"
			}
			a := w.text
			if a == "--" {
				i++
				break
			}
			if a == "-n" || a == "--non-interactive" || a == "-k" || a == "-K" || a == "-H" ||
				a == "-b" || a == "--background" || a == "-E" || a == "--preserve-env" {
				i++
				continue
			}
			if a == "-i" || a == "--login" || a == "-s" || a == "--shell" {
				interactive = true
				i++
				continue
			}
			if a == "-u" || a == "--user" || a == "-g" || a == "--group" || a == "-p" || a == "-D" || a == "-C" {
				if i+1 >= len(words) || words[i+1].dynamic {
					return 0, false, false, fmt.Sprintf("sudo option %q requires a static argument", a)
				}
				i += 2
				continue
			}
			if strings.HasPrefix(a, "--user=") || strings.HasPrefix(a, "--group=") {
				i++
				continue
			}
			if strings.HasPrefix(a, "-") {
				return 0, false, false, fmt.Sprintf("unrecognised option %q for sudo", a)
			}
			if eq := strings.IndexByte(a, '='); eq > 0 {
				if isExecEnvVar(a[:eq]) {
					return 0, false, false, fmt.Sprintf("sudo modifies execution-affecting variable %s", a[:eq])
				}
				i++
				continue
			}
			break
		}
		if i >= len(words) {
			if interactive {
				return 0, false, false, "sudo opens an interactive shell"
			}
			return 0, false, false, ""
		}
		return i, true, true, ""

	case "doas":
		i := 1
		for i < len(words) {
			w := words[i]
			if w.dynamic {
				return 0, false, false, "uses a dynamic option for doas"
			}
			a := w.text
			if a == "--" {
				i++
				break
			}
			if a == "-n" {
				i++
				continue
			}
			if a == "-s" {
				return 0, false, false, "doas -s opens a shell"
			}
			if a == "-u" || a == "-a" || a == "-C" {
				if i+1 >= len(words) || words[i+1].dynamic {
					return 0, false, false, fmt.Sprintf("doas option %q requires a static argument", a)
				}
				i += 2
				continue
			}
			if strings.HasPrefix(a, "-") {
				return 0, false, false, fmt.Sprintf("unrecognised option %q for doas", a)
			}
			break
		}
		if i >= len(words) {
			return 0, false, false, ""
		}
		return i, true, true, ""

	case "taskset":
		i := 1
		hasCPUList := false
		for i < len(words) {
			w := words[i]
			if w.dynamic {
				return 0, false, false, "uses a dynamic option for taskset"
			}
			a := w.text
			if a == "--" {
				i++
				break
			}
			if a == "-a" || a == "--all-tasks" {
				i++
				continue
			}
			if a == "-c" || a == "--cpu-list" {
				if i+1 >= len(words) || words[i+1].dynamic {
					return 0, false, false, "taskset -c requires a static CPU list"
				}
				hasCPUList = true
				i += 2
				continue
			}
			if strings.HasPrefix(a, "--cpu-list=") || (strings.HasPrefix(a, "-c") && len(a) > 2) {
				hasCPUList = true
				i++
				continue
			}
			if strings.HasPrefix(a, "-") {
				return 0, false, false, fmt.Sprintf("unrecognised option %q for taskset", a)
			}
			break
		}
		if !hasCPUList {
			if i >= len(words) || words[i].dynamic {
				return 0, false, false, "taskset is missing a static CPU mask"
			}
			i++
		}
		if i >= len(words) {
			return 0, false, false, "taskset is missing an inner command"
		}
		if !words[i].dynamic && strings.HasPrefix(words[i].text, "-") {
			return 0, false, false, fmt.Sprintf("unexpected option %q after mask for taskset", words[i].text)
		}
		return i, false, true, ""

	case "prlimit":
		i := 1
		for i < len(words) {
			w := words[i]
			if w.dynamic {
				return 0, false, false, "uses a dynamic option for prlimit"
			}
			a := w.text
			if a == "--" {
				i++
				break
			}
			if !strings.HasPrefix(a, "-") {
				break
			}
			if a == "--noheadings" || a == "--raw" || a == "--verbose" ||
				strings.HasPrefix(a, "--as=") || strings.HasPrefix(a, "--core=") ||
				strings.HasPrefix(a, "--cpu=") || strings.HasPrefix(a, "--data=") ||
				strings.HasPrefix(a, "--fsize=") || strings.HasPrefix(a, "--locks=") ||
				strings.HasPrefix(a, "--memlock=") || strings.HasPrefix(a, "--msgqueue=") ||
				strings.HasPrefix(a, "--nice=") || strings.HasPrefix(a, "--nofile=") ||
				strings.HasPrefix(a, "--nproc=") || strings.HasPrefix(a, "--rss=") ||
				strings.HasPrefix(a, "--rtprio=") || strings.HasPrefix(a, "--rttime=") ||
				strings.HasPrefix(a, "--sigpending=") || strings.HasPrefix(a, "--stack=") {
				i++
				continue
			}
			return 0, false, false, fmt.Sprintf("unrecognised option %q for prlimit", a)
		}
		if i >= len(words) {
			return 0, false, false, ""
		}
		return i, false, true, ""

	case "setarch", "linux32", "linux64":
		i := 1
		for i < len(words) {
			w := words[i]
			if w.dynamic {
				return 0, false, false, fmt.Sprintf("uses a dynamic option for %s", prog)
			}
			a := w.text
			if a == "--" {
				i++
				break
			}
			if !strings.HasPrefix(a, "-") {
				break
			}
			switch a {
			case "-R", "--addr-no-randomize", "-3", "--3gb", "-B", "-F", "-I", "-L", "-S", "-T", "-X", "-Z", "--uname-2.6", "-v", "--verbose":
				i++
			default:
				return 0, false, false, fmt.Sprintf("unrecognised option %q for %s", a, prog)
			}
		}
		if prog == "setarch" {
			if i >= len(words) || words[i].dynamic {
				return 0, false, false, "setarch is missing a static architecture name"
			}
			i++
		}
		if i >= len(words) {
			return 0, false, false, fmt.Sprintf("%s spawns a default shell when no command is given", prog)
		}
		if !words[i].dynamic && strings.HasPrefix(words[i].text, "-") {
			return 0, false, false, fmt.Sprintf("unexpected option %q after architecture for %s", words[i].text, prog)
		}
		return i, false, true, ""

	case "chrt":
		i := 1
		for i < len(words) {
			w := words[i]
			if w.dynamic {
				return 0, false, false, "uses a dynamic option for chrt"
			}
			a := w.text
			if a == "--" {
				i++
				break
			}
			if !strings.HasPrefix(a, "-") {
				break
			}
			switch a {
			case "-b", "--batch", "-d", "--deadline", "-f", "--fifo", "-i", "--idle",
				"-o", "--other", "-r", "--rr", "-R", "--reset-on-fork", "-a", "--all-tasks":
				i++
			default:
				return 0, false, false, fmt.Sprintf("unrecognised option %q for chrt", a)
			}
		}
		// Priority positional.
		if i >= len(words) || words[i].dynamic {
			return 0, false, false, "chrt is missing a static priority"
		}
		i++
		if i >= len(words) {
			return 0, false, false, "chrt is missing an inner command"
		}
		if !words[i].dynamic && strings.HasPrefix(words[i].text, "-") {
			return 0, false, false, fmt.Sprintf("unexpected option %q after priority for chrt", words[i].text)
		}
		return i, false, true, ""

	case "strace", "ltrace":
		i := 1
		attachPID := false
		for i < len(words) {
			w := words[i]
			if w.dynamic {
				return 0, false, false, fmt.Sprintf("uses a dynamic option for %s", prog)
			}
			a := w.text
			if a == "--" {
				i++
				break
			}
			if !strings.HasPrefix(a, "-") {
				break
			}
			switch {
			case a == "-E" || strings.HasPrefix(a, "-E") || a == "--env" || strings.HasPrefix(a, "--env="):
				return 0, false, false, fmt.Sprintf("%s modifies environment variables via %s", prog, a)
			case a == "-p" || a == "--attach":
				if i+1 >= len(words) || words[i+1].dynamic {
					return 0, false, false, fmt.Sprintf("%s %s requires a static PID", prog, a)
				}
				attachPID = true
				i += 2
			case strings.HasPrefix(a, "--attach="):
				attachPID = true
				i++
			case a == "-o" || a == "--output":
				if i+1 >= len(words) || words[i+1].dynamic {
					return 0, false, false, fmt.Sprintf("%s %s requires a static output path", prog, a)
				}
				if p.checkSensitiveDest(words[i+1].text) {
					return 0, false, false, p.opaqueReason
				}
				i += 2
			case strings.HasPrefix(a, "--output="):
				if p.checkSensitiveDest(strings.TrimPrefix(a, "--output=")) {
					return 0, false, false, p.opaqueReason
				}
				i++
			case a == "-e" || a == "-s" || a == "-P" || a == "-S" || a == "-a" || a == "-b":
				if i+1 >= len(words) || words[i+1].dynamic {
					return 0, false, false, fmt.Sprintf("%s option %q requires a static argument", prog, a)
				}
				i += 2
			case a == "-f" || a == "-ff" || a == "-c" || a == "-C" || a == "-i" || a == "-k" ||
				a == "-q" || a == "-qq" || a == "-r" || a == "-t" || a == "-tt" || a == "-ttt" ||
				a == "-T" || a == "-v" || a == "-x" || a == "-xx" || a == "-y" || a == "-yy" ||
				a == "-z" || a == "-Z" || a == "--follow-forks" || a == "--summary-only" || a == "--quiet":
				i++
			default:
				return 0, false, false, fmt.Sprintf("unrecognised option %q for %s", a, prog)
			}
		}
		if i >= len(words) {
			if attachPID {
				return 0, false, false, ""
			}
			return 0, false, false, fmt.Sprintf("%s is missing an inner command", prog)
		}
		return i, true, true, ""

	case "chroot":
		i := 1
		for i < len(words) {
			w := words[i]
			if w.dynamic {
				return 0, false, false, "uses a dynamic option for chroot"
			}
			a := w.text
			if a == "--" {
				i++
				break
			}
			if !strings.HasPrefix(a, "-") {
				break
			}
			if a == "--skip-chdir" || strings.HasPrefix(a, "--userspec=") || strings.HasPrefix(a, "--groups=") {
				i++
				continue
			}
			return 0, false, false, fmt.Sprintf("unrecognised option %q for chroot", a)
		}
		if i >= len(words) || words[i].dynamic {
			return 0, false, false, "chroot is missing a static root directory"
		}
		i++
		if i >= len(words) {
			return 0, false, false, "chroot spawns a default shell when no command is given"
		}
		return i, true, true, ""

	case "unshare":
		i := 1
		for i < len(words) {
			w := words[i]
			if w.dynamic {
				return 0, false, false, "uses a dynamic option for unshare"
			}
			a := w.text
			if a == "--" {
				i++
				break
			}
			if !strings.HasPrefix(a, "-") {
				break
			}
			switch a {
			case "-m", "--mount", "-u", "--uts", "-i", "--ipc", "-n", "--net", "-p", "--pid",
				"-U", "--user", "-C", "--cgroup", "-f", "--fork", "-r", "--map-root-user", "--mount-proc":
				i++
			default:
				return 0, false, false, fmt.Sprintf("unrecognised option %q for unshare", a)
			}
		}
		if i >= len(words) {
			return 0, false, false, "unshare spawns a default shell when no command is given"
		}
		return i, true, true, ""

	case "nsenter":
		i := 1
		for i < len(words) {
			w := words[i]
			if w.dynamic {
				return 0, false, false, "uses a dynamic option for nsenter"
			}
			a := w.text
			if a == "--" {
				i++
				break
			}
			if !strings.HasPrefix(a, "-") {
				break
			}
			switch {
			case a == "-m" || a == "--mount" || a == "-u" || a == "--uts" || a == "-i" || a == "--ipc" ||
				a == "-n" || a == "--net" || a == "-p" || a == "--pid" || a == "-U" || a == "--user" ||
				a == "-C" || a == "--cgroup" || a == "-F" || a == "--no-fork":
				i++
			case a == "-t" || a == "--target":
				if i+1 >= len(words) || words[i+1].dynamic {
					return 0, false, false, "nsenter -t requires a static target PID"
				}
				i += 2
			case strings.HasPrefix(a, "--target="):
				i++
			default:
				return 0, false, false, fmt.Sprintf("unrecognised option %q for nsenter", a)
			}
		}
		if i >= len(words) {
			return 0, false, false, "nsenter spawns a default shell when no command is given"
		}
		return i, true, true, ""
	}
	return 0, false, false, ""
}

func isSignedIntFlag(s string) bool {
	if len(s) < 2 || s[0] != '-' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// Shell interpreters (`sh`, `bash`, `dash`, `zsh`, ...)
// ---------------------------------------------------------------------------

func isShellInterpreter(prog string) bool {
	switch prog {
	case "sh", "bash", "dash", "zsh", "ksh", "ash", "fish", "csh", "tcsh", "rbash", "rksh":
		return true
	default:
		return false
	}
}

func (p *astExtractor) inspectShellInterpreter(prog string, words []parsedWord, hasDynamicHdoc bool) {
	hasCFlag := false
	cCount := 0
	inlineCommand := ""
	hasInlineEq := false
	operandIdx := -1

	i := 1
	for i < len(words) {
		w := words[i]
		if w.dynamic {
			p.failOpaque(fmt.Sprintf("uses a dynamic option or script argument for %s", prog))
			return
		}
		a := w.text
		if a == "--" {
			if i+1 < len(words) {
				operandIdx = i + 1
			}
			break
		}
		if a == "-" {
			if !hasCFlag {
				p.failOpaque(fmt.Sprintf("%s reads commands from standard input", prog))
				return
			}
			operandIdx = i
			break
		}
		if !strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "+") {
			operandIdx = i
			break
		}
		if strings.HasPrefix(a, "--") {
			switch {
			case a == "--command":
				hasCFlag = true
				cCount++
				i++
			case strings.HasPrefix(a, "--command="):
				hasCFlag = true
				cCount++
				hasInlineEq = true
				inlineCommand = strings.TrimPrefix(a, "--command=")
				i++
			case a == "--norc" || a == "--noprofile" || a == "--posix" || a == "--login" ||
				a == "--restricted" || a == "--verbose" || a == "--noediting":
				i++
			default:
				p.failOpaque(fmt.Sprintf("unrecognised option %q for %s", a, prog))
				return
			}
			continue
		}
		// Short option cluster (`-eu`, `+e`, `-lc`, `-o pipefail`, `-O extglob`).
		flags := a[1:]
		if flags == "" {
			p.failOpaque(fmt.Sprintf("unrecognised option %q for %s", a, prog))
			return
		}
		needsArg := false
		for k := 0; k < len(flags); k++ {
			ch := flags[k]
			switch ch {
			case 'c':
				if a[0] == '+' {
					p.failOpaque(fmt.Sprintf("unrecognised option %q for %s", a, prog))
					return
				}
				hasCFlag = true
				cCount++
			case 's':
				p.failOpaque(fmt.Sprintf("%s -s reads commands from standard input", prog))
				return
			case 'o', 'O':
				if k+1 < len(flags) {
					k = len(flags)
				} else {
					needsArg = true
				}
			case 'e', 'u', 'x', 'f', 'h', 'k', 'm', 'n', 'p', 'v', 'a', 'b', 'C', 'H', 'P', 'B', 'T', 'l', 'i', 'r':
				continue
			default:
				p.failOpaque(fmt.Sprintf("unrecognised option %q for %s", a, prog))
				return
			}
		}
		i++
		if needsArg {
			if i >= len(words) || words[i].dynamic {
				p.failOpaque(fmt.Sprintf("%s option %q requires a static argument", prog, a))
				return
			}
			i++
		}
	}

	if cCount > 1 {
		p.failOpaque(fmt.Sprintf("repeated -c option for %s", prog))
		return
	}
	if hasCFlag {
		var script string
		if hasInlineEq {
			script = inlineCommand
		} else {
			if operandIdx < 0 || operandIdx >= len(words) {
				p.failOpaque(fmt.Sprintf("%s -c is missing its command string", prog))
				return
			}
			if words[operandIdx].dynamic {
				p.failOpaque(fmt.Sprintf("%s -c runs a dynamic command string", prog))
				return
			}
			script = words[operandIdx].text
		}
		p.parseNestedInlineScript(prog, script)
		return
	}

	if operandIdx < 0 || operandIdx >= len(words) {
		p.failOpaque(fmt.Sprintf("interactive or standard-input %s invocation", prog))
		return
	}
	if words[operandIdx].dynamic {
		p.failOpaque(fmt.Sprintf("%s runs a dynamic script path", prog))
		return
	}
	if p.isWrittenPath(words[operandIdx].text) {
		p.failOpaque(fmt.Sprintf("%s executes script %q created earlier in the same script", prog, words[operandIdx].text))
		return
	}
	p.emitCommand(words, hasDynamicHdoc)
}

// ---------------------------------------------------------------------------
// `find`, `awk`, `sed`, and code interpreters (strict fail-closed — Items B & C)
// ---------------------------------------------------------------------------

func checkFindCommand(words []parsedWord) string {
	// Strict allowlist of safe read-only find options and predicates (Item B).
	// Any action that deletes, writes files, executes commands, or any
	// unrecognised flag fails opaque.
	expectVal := false
	for i := 1; i < len(words); i++ {
		w := words[i]
		if expectVal {
			expectVal = false
			continue
		}
		if w.dynamic {
			// Dynamic token in flag/action position could expand to `-delete` or `-exec`.
			return "find uses a variable or substitution in an expression or action position"
		}
		a := w.text
		switch a {
		case "-exec", "-execdir", "-ok", "-okdir":
			return fmt.Sprintf("find %s executes arbitrary commands", a)
		case "-delete":
			return "find -delete deletes matching files directly"
		case "-fprint", "-fprint0", "-fprintf", "-fls":
			return fmt.Sprintf("find %s writes directly to files", a)
		case "-name", "-iname", "-path", "-ipath", "-wholename", "-iwholename",
			"-regex", "-iregex", "-type", "-xtype", "-maxdepth", "-mindepth",
			"-size", "-mtime", "-mmin", "-atime", "-amin", "-ctime", "-cmin",
			"-newer", "-anewer", "-cnewer", "-perm", "-user", "-group", "-uid", "-gid",
			"-inum", "-links", "-samefile", "-lname", "-ilname", "-fstype",
			"-printf", "-regextype", "-D":
			expectVal = true
		case "-H", "-L", "-P", "-depth", "-d", "-daystart", "-follow",
			"-empty", "-readable", "-writable", "-executable",
			"-prune", "-print", "-print0", "-ls", "-mount", "-xdev",
			"-ignore_readdir_race", "-noignore_readdir_race",
			"-not", "-a", "-and", "-o", "-or", "-true", "-false", "-nouser", "-nogroup":
			// Known safe zero-argument predicate/option.
		default:
			if strings.HasPrefix(a, "-O") && len(a) == 3 && a[2] >= '0' && a[2] <= '3' {
				continue
			}
			if strings.HasPrefix(a, "-") && a != "-" {
				return fmt.Sprintf("unrecognised option or action %q for find", a)
			}
		}
	}
	return ""
}

func checkAwkCommand(prog string, words []parsedWord) string {
	i := 1
	for i < len(words) {
		w := words[i]
		if w.dynamic {
			return fmt.Sprintf("%s uses a dynamic option or program", prog)
		}
		a := w.text
		if a == "--" {
			i++
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			break
		}
		switch {
		case a == "-F" || a == "-v" || a == "--field-separator" || a == "--assign":
			if i+1 >= len(words) {
				return fmt.Sprintf("%s option %q is missing its argument", prog, a)
			}
			i += 2
		case strings.HasPrefix(a, "-F") || strings.HasPrefix(a, "-v") ||
			strings.HasPrefix(a, "--field-separator=") || strings.HasPrefix(a, "--assign="):
			i++
		case a == "-f" || strings.HasPrefix(a, "-f") || a == "--file" || strings.HasPrefix(a, "--file=") ||
			a == "-e" || a == "--source" || strings.HasPrefix(a, "--source=") ||
			a == "-i" || a == "--include" || strings.HasPrefix(a, "--include=") ||
			a == "-l" || a == "--load" || strings.HasPrefix(a, "--load=") ||
			a == "-E" || a == "--exec":
			return fmt.Sprintf("%s option %q loads external or inline code", prog, a)
		default:
			return fmt.Sprintf("unrecognised option %q for %s", a, prog)
		}
	}
	if i >= len(words) {
		return fmt.Sprintf("%s is missing an inline program", prog)
	}
	if words[i].dynamic {
		return fmt.Sprintf("%s runs a dynamic program string", prog)
	}
	if reason := inspectAwkProgram(prog, words[i].text); reason != "" {
		return reason
	}
	// Reject GNU getopt permuted options after the awk program (unless after `--`).
	sawDD := false
	for k := i + 1; k < len(words); k++ {
		if !sawDD && !words[k].dynamic {
			if words[k].text == "--" {
				sawDD = true
				continue
			}
			if strings.HasPrefix(words[k].text, "-") && words[k].text != "-" {
				return fmt.Sprintf("unexpected option %q after %s program", words[k].text, prog)
			}
		}
	}
	return ""
}

// inspectAwkProgram scans a static literal awk program and fails opaque if it
// invokes system(), getline, pipes (| or |&), file-append (>>), output
// redirection after print/printf (>), or gawk @load/@include directives.
func inspectAwkProgram(prog, src string) string {
	inPrintStmt := false
	inStr := false
	inRegex := false
	prevTok := ""

	for i := 0; i < len(src); i++ {
		c := src[i]
		if inStr {
			if c == '\\' && i+1 < len(src) {
				i++
				continue
			}
			if c == '"' {
				inStr = false
			}
			continue
		}
		if inRegex {
			if c == '\\' && i+1 < len(src) {
				i++
				continue
			}
			if c == '[' {
				// Skip regex character class.
				i++
				for i < len(src) && src[i] != ']' {
					if src[i] == '\\' && i+1 < len(src) {
						i++
					}
					i++
				}
				continue
			}
			if c == '/' {
				inRegex = false
			}
			continue
		}
		if c == '#' {
			// Comment to end of line.
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		}
		if c == '"' {
			inStr = true
			prevTok = "str"
			continue
		}
		if c == '/' {
			// '/' starts a regex literal unless preceded by an expression value
			// (identifier, number, ')', ']', "str").
			if prevTok != "ident" && prevTok != "num" && prevTok != ")" && prevTok != "]" && prevTok != "str" {
				inRegex = true
				prevTok = "regex"
				continue
			}
			prevTok = "/"
			continue
		}
		if c == '@' {
			return fmt.Sprintf("%s program uses an @ directive (such as @load or @include)", prog)
		}
		if c == '|' {
			// Allow logical OR `||`, reject pipes `|` and coprocess `|&`.
			if i+1 < len(src) && src[i+1] == '|' {
				i++
				prevTok = "||"
				continue
			}
			return fmt.Sprintf("%s program pipes to or from an external command", prog)
		}
		if c == '>' {
			if i+1 < len(src) && src[i+1] == '>' {
				return fmt.Sprintf("%s program appends output to a file (>>)", prog)
			}
			if inPrintStmt {
				return fmt.Sprintf("%s program redirects print output to a file (>)", prog)
			}
			prevTok = ">"
			continue
		}
		if c == ';' || c == '\n' || c == '{' || c == '}' {
			inPrintStmt = false
			prevTok = string(c)
			continue
		}
		if isIdentStart(c) {
			j := i + 1
			for j < len(src) && isIdentCont(src[j]) {
				j++
			}
			ident := src[i:j]
			switch ident {
			case "system":
				return fmt.Sprintf("%s program calls system() to run shell commands", prog)
			case "getline":
				return fmt.Sprintf("%s program uses getline (can read from commands or arbitrary files)", prog)
			case "print", "printf":
				inPrintStmt = true
			}
			prevTok = "ident"
			i = j - 1
			continue
		}
		if c >= '0' && c <= '9' {
			j := i + 1
			for j < len(src) && ((src[j] >= '0' && src[j] <= '9') || src[j] == '.') {
				j++
			}
			prevTok = "num"
			i = j - 1
			continue
		}
		if c == ' ' || c == '\t' || c == '\r' {
			continue
		}
		prevTok = string(c)
	}
	if inStr || inRegex {
		return fmt.Sprintf("%s program has an unterminated string or regex", prog)
	}
	return ""
}

func isIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isIdentCont(b byte) bool {
	return isIdentStart(b) || (b >= '0' && b <= '9')
}

// checkSedCommand enforces a strict option grammar and full character-by-character
// sed script parser (Item B). Anything outside the safe subset fails opaque.
func checkSedCommand(prog string, words []parsedWord) string {
	var scripts []string
	i := 1
	for i < len(words) {
		w := words[i]
		if w.dynamic {
			return fmt.Sprintf("%s uses a dynamic option", prog)
		}
		a := w.text
		if a == "--" {
			i++
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			break
		}
		switch {
		case a == "-n" || a == "--quiet" || a == "--silent" ||
			a == "-E" || a == "-r" || a == "--regexp-extended" ||
			a == "-z" || a == "--null-data" ||
			a == "-i" || a == "--in-place" ||
			strings.HasPrefix(a, "-i") || strings.HasPrefix(a, "--in-place="):
			i++
		case a == "-e" || a == "--expression":
			if i+1 >= len(words) || words[i+1].dynamic {
				return fmt.Sprintf("%s -e requires a static script expression", prog)
			}
			scripts = append(scripts, words[i+1].text)
			i += 2
		case strings.HasPrefix(a, "--expression="):
			scripts = append(scripts, strings.TrimPrefix(a, "--expression="))
			i++
		case a == "-f" || strings.HasPrefix(a, "-f") || a == "--file" || strings.HasPrefix(a, "--file="):
			return fmt.Sprintf("%s loads commands from an external script file (%s)", prog, a)
		default:
			// Combined short flags like -ni, -nE, -rn, -ne.
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 2 {
				flags := a[1:]
				consumedNext := false
				for k := 0; k < len(flags); k++ {
					switch flags[k] {
					case 'n', 'E', 'r', 'z':
						continue
					case 'e':
						if k+1 < len(flags) {
							scripts = append(scripts, flags[k+1:])
							k = len(flags)
						} else {
							if i+1 >= len(words) || words[i+1].dynamic {
								return fmt.Sprintf("%s -e requires a static script expression", prog)
							}
							scripts = append(scripts, words[i+1].text)
							consumedNext = true
						}
					default:
						return fmt.Sprintf("unrecognised option %q for %s", a, prog)
					}
				}
				i++
				if consumedNext {
					i++
				}
				continue
			}
			return fmt.Sprintf("unrecognised option %q for %s", a, prog)
		}
	}

	if len(scripts) == 0 {
		if i >= len(words) {
			return fmt.Sprintf("%s is missing a script expression", prog)
		}
		if words[i].dynamic {
			return fmt.Sprintf("%s runs a dynamic script expression", prog)
		}
		scripts = append(scripts, words[i].text)
		i++
	}
	// Reject GNU getopt permuted options after script/filenames (e.g. `sed 's/a/b/' file -e 'e'`).
	sawDD := false
	for k := i; k < len(words); k++ {
		if !sawDD && !words[k].dynamic {
			if words[k].text == "--" {
				sawDD = true
				continue
			}
			if strings.HasPrefix(words[k].text, "-") && words[k].text != "-" {
				return fmt.Sprintf("unexpected option %q after %s script", words[k].text, prog)
			}
		}
	}

	for _, sc := range scripts {
		if reason := parseSafeSedScript(sc); reason != "" {
			return reason
		}
	}
	return ""
}

// parseSafeSedScript parses a complete sed script strictly. Only safe,
// side-effect-free commands (p/P/d/D/q/Q/n/N/h/H/g/G/x/l/=/z/s/y) with fully
// parsed addresses (numbers, $, ~step, /regex/, \cREGEXc, ranges, !) and safe
// s/// flags (g/i/I/m/M/p/digits) are accepted. Any e/w/W/r/R, brace block,
// unknown command, or unparseable syntax fails opaque.
func parseSafeSedScript(script string) string {
	n := len(script)
	i := 0

	skipWS := func() {
		for i < n && (script[i] == ' ' || script[i] == '\t' || script[i] == '\r') {
			i++
		}
	}

	// parseDelimited scans from right after the opening delimiter delim up to
	// the matching unescaped delim (respecting [...] character classes when isRegex).
	parseDelimited := func(delim byte, isRegex bool) bool {
		if delim == '\n' || delim == '\\' {
			return false
		}
		for i < n {
			c := script[i]
			if c == '\\' {
				if i+1 >= n {
					return false
				}
				i += 2
				continue
			}
			if isRegex && c == '[' {
				i++
				if i < n && script[i] == '^' {
					i++
				}
				if i < n && script[i] == ']' {
					i++
				}
				for i < n && script[i] != ']' {
					if script[i] == '[' && i+1 < n && (script[i+1] == ':' || script[i+1] == '.' || script[i+1] == '=') {
						closer := script[i+1]
						i += 2
						for i+1 < n && !(script[i] == closer && script[i+1] == ']') {
							i++
						}
						if i+1 < n {
							i += 2
						}
						continue
					}
					if script[i] == '\\' && i+1 < n {
						i += 2
						continue
					}
					i++
				}
				if i >= n {
					return false
				}
				i++ // consume ']'
				continue
			}
			if c == delim {
				i++
				return true
			}
			i++
		}
		return false
	}

	parseOneAddress := func() (matched bool, ok bool) {
		skipWS()
		if i >= n {
			return false, true
		}
		switch {
		case script[i] == '$':
			i++
			return true, true
		case script[i] >= '0' && script[i] <= '9':
			for i < n && script[i] >= '0' && script[i] <= '9' {
				i++
			}
			if i < n && script[i] == '~' {
				i++
				if i >= n || script[i] < '0' || script[i] > '9' {
					return false, false
				}
				for i < n && script[i] >= '0' && script[i] <= '9' {
					i++
				}
			}
			return true, true
		case script[i] == '/':
			i++
			if !parseDelimited('/', true) {
				return false, false
			}
			// Optional regex address flags (I, M).
			for i < n && (script[i] == 'I' || script[i] == 'M') {
				i++
			}
			return true, true
		case script[i] == '\\':
			if i+1 >= n {
				return false, false
			}
			delim := script[i+1]
			i += 2
			if !parseDelimited(delim, true) {
				return false, false
			}
			for i < n && (script[i] == 'I' || script[i] == 'M') {
				i++
			}
			return true, true
		default:
			return false, true
		}
	}

	for i < n {
		skipWS()
		if i >= n {
			break
		}
		if script[i] == ';' || script[i] == '\n' {
			i++
			continue
		}
		if script[i] == '#' {
			for i < n && script[i] != '\n' {
				i++
			}
			continue
		}

		// Parse optional address or address1,address2 range.
		addr1, ok := parseOneAddress()
		if !ok {
			return "sed script has an unparseable address"
		}
		if addr1 {
			skipWS()
			if i < n && script[i] == ',' {
				i++
				skipWS()
				if i < n && (script[i] == '+' || script[i] == '~') {
					i++
					if i >= n || script[i] < '0' || script[i] > '9' {
						return "sed script has an unparseable range offset"
					}
					for i < n && script[i] >= '0' && script[i] <= '9' {
						i++
					}
				} else {
					addr2, ok2 := parseOneAddress()
					if !ok2 || !addr2 {
						return "sed script has an unparseable address range"
					}
				}
			}
		}
		skipWS()
		for i < n && script[i] == '!' {
			i++
			skipWS()
		}
		if i >= n {
			return "sed script has a dangling address with no command"
		}

		cmd := script[i]
		i++
		switch cmd {
		case 'p', 'P', 'd', 'D', 'q', 'Q', 'n', 'N', 'h', 'H', 'g', 'G', 'x', 'l', '=', 'z':
			// Optional numeric exit code for q/Q.
			if cmd == 'q' || cmd == 'Q' {
				skipWS()
				for i < n && script[i] >= '0' && script[i] <= '9' {
					i++
				}
			}
			skipWS()
			if i < n && script[i] != ';' && script[i] != '\n' && script[i] != '#' {
				return fmt.Sprintf("sed command %q has unexpected trailing text", cmd)
			}

		case 's':
			if i >= n {
				return "sed substitution is missing its delimiter"
			}
			delim := script[i]
			i++
			if !parseDelimited(delim, true) {
				return "sed substitution has an unterminated pattern"
			}
			if !parseDelimited(delim, false) {
				return "sed substitution has an unterminated replacement"
			}
			// Parse substitution flags strictly.
			for i < n && script[i] != ';' && script[i] != '\n' && script[i] != '#' && script[i] != ' ' && script[i] != '\t' {
				fl := script[i]
				switch {
				case fl == 'g' || fl == 'i' || fl == 'I' || fl == 'm' || fl == 'M' || fl == 'p' || (fl >= '0' && fl <= '9'):
					i++
				case fl == 'e':
					return "sed substitution uses the 'e' flag to execute shell commands"
				case fl == 'w' || fl == 'W':
					return "sed substitution writes to an external file via the 'w' flag"
				default:
					return fmt.Sprintf("sed substitution uses unrecognised flag %q", fl)
				}
			}

		case 'y':
			if i >= n {
				return "sed transliteration (y) is missing its delimiter"
			}
			delim := script[i]
			i++
			if !parseDelimited(delim, false) || !parseDelimited(delim, false) {
				return "sed transliteration (y) is unterminated"
			}

		case 'e':
			return "sed script uses the 'e' command to execute shell commands"
		case 'w', 'W', 'r', 'R':
			return fmt.Sprintf("sed script reads or writes files directly via %q", cmd)
		case '{', '}':
			return "sed script uses grouped brace blocks"
		default:
			return fmt.Sprintf("sed script uses unrecognised or unsupported command %q", cmd)
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Code interpreters (`python*`, `node`, `bun`, `deno`, `perl`, `ruby`, `php`, `lua*`)
// ---------------------------------------------------------------------------

func isPythonInterpreter(prog string) bool {
	if prog == "python" || prog == "python2" || prog == "python3" {
		return true
	}
	return strings.HasPrefix(prog, "python3.") || strings.HasPrefix(prog, "python2.")
}

func isCodeInterpreter(prog string) bool {
	if isPythonInterpreter(prog) {
		return true
	}
	switch prog {
	case "node", "nodejs", "bun", "deno", "perl", "ruby", "php", "lua", "luajit":
		return true
	}
	return strings.HasPrefix(prog, "lua5")
}

func (p *astExtractor) checkCodeInterpreter(prog string, words []parsedWord) string {
	switch {
	case isPythonInterpreter(prog):
		return p.checkPythonInterpreter(prog, words)
	case prog == "node" || prog == "nodejs" || prog == "bun" || prog == "deno":
		return p.checkJSInterpreter(prog, words)
	default:
		return p.checkOtherInterpreter(prog, words)
	}
}

func (p *astExtractor) checkPythonInterpreter(prog string, words []parsedWord) string {
	i := 1
	for i < len(words) {
		w := words[i]
		if w.dynamic {
			return fmt.Sprintf("%s uses a dynamic option or script path", prog)
		}
		a := w.text
		if a == "--" {
			i++
			break
		}
		if a == "-" {
			return fmt.Sprintf("%s reads code from standard input", prog)
		}
		if !strings.HasPrefix(a, "-") {
			break
		}
		switch {
		case strings.HasPrefix(a, "--"):
			return fmt.Sprintf("unrecognised option %q for %s", a, prog)
		default:
			// Short flag cluster: allow ONLY safe zero-arg flags (u, B, E, I, O, P, s, S, v, q, b, d).
			flags := a[1:]
			for k := 0; k < len(flags); k++ {
				switch flags[k] {
				case 'u', 'B', 'E', 'I', 'O', 'P', 's', 'S', 'v', 'q', 'b', 'd':
					continue
				case 'c':
					return fmt.Sprintf("%s runs inline code via -c", prog)
				case 'm':
					return fmt.Sprintf("%s runs module code via -m", prog)
				case 'i':
					return fmt.Sprintf("%s enters interactive mode (-i)", prog)
				default:
					return fmt.Sprintf("unrecognised option %q for %s", a, prog)
				}
			}
			i++
		}
	}
	if i >= len(words) {
		return fmt.Sprintf("interactive or standard-input %s invocation", prog)
	}
	if words[i].dynamic {
		return fmt.Sprintf("%s runs a dynamic script path", prog)
	}
	if p.isWrittenPath(words[i].text) {
		return fmt.Sprintf("%s executes script %q created earlier in the same script", prog, words[i].text)
	}
	return ""
}

func (p *astExtractor) checkJSInterpreter(prog string, words []parsedWord) string {
	i := 1
	for i < len(words) {
		w := words[i]
		if w.dynamic {
			return fmt.Sprintf("%s uses a dynamic option or script path", prog)
		}
		a := w.text
		if a == "--" {
			i++
			break
		}
		if a == "-" {
			return fmt.Sprintf("%s reads code from standard input", prog)
		}
		if !strings.HasPrefix(a, "-") {
			break
		}
		switch {
		case a == "--test" || a == "--no-warnings" || a == "--enable-source-maps" || a == "--trace-warnings" || a == "--check":
			i++
		case a == "-e" || a == "--eval" || strings.HasPrefix(a, "--eval=") ||
			a == "-p" || a == "--print" || strings.HasPrefix(a, "--print="):
			return fmt.Sprintf("%s executes inline code via %s", prog, a)
		case a == "-r" || a == "--require" || strings.HasPrefix(a, "--require=") ||
			a == "--import" || strings.HasPrefix(a, "--import=") ||
			a == "--loader" || strings.HasPrefix(a, "--loader=") ||
			a == "--experimental-loader" || strings.HasPrefix(a, "--experimental-loader=") ||
			a == "--preload" || strings.HasPrefix(a, "--preload="):
			return fmt.Sprintf("%s preloads code via %s", prog, a)
		case a == "-i" || a == "--interactive":
			return fmt.Sprintf("%s enters interactive mode (%s)", prog, a)
		default:
			return fmt.Sprintf("unrecognised option %q for %s", a, prog)
		}
	}
	if i >= len(words) {
		return fmt.Sprintf("interactive or standard-input %s invocation", prog)
	}
	if words[i].dynamic {
		return fmt.Sprintf("%s runs a dynamic script path", prog)
	}
	if p.isWrittenPath(words[i].text) {
		return fmt.Sprintf("%s executes script %q created earlier in the same script", prog, words[i].text)
	}
	return ""
}

func (p *astExtractor) checkOtherInterpreter(prog string, words []parsedWord) string {
	i := 1
	for i < len(words) {
		w := words[i]
		if w.dynamic {
			return fmt.Sprintf("%s uses a dynamic option or script path", prog)
		}
		a := w.text
		if a == "--" {
			i++
			break
		}
		if a == "-" {
			return fmt.Sprintf("%s reads code from standard input", prog)
		}
		if !strings.HasPrefix(a, "-") {
			break
		}
		if a == "-w" {
			i++
			continue
		}
		return fmt.Sprintf("unrecognised or inline-code option %q for %s", a, prog)
	}
	if i >= len(words) {
		return fmt.Sprintf("interactive or standard-input %s invocation", prog)
	}
	if words[i].dynamic {
		return fmt.Sprintf("%s runs a dynamic script path", prog)
	}
	if p.isWrittenPath(words[i].text) {
		return fmt.Sprintf("%s executes script %q created earlier in the same script", prog, words[i].text)
	}
	return ""
}

// ---------------------------------------------------------------------------
// Global-flag normalization for starter-preset CLIs (git, kubectl, terraform, doctl)
// ---------------------------------------------------------------------------

// normalizeGlobalFlagForms returns additional canonical word sequences with
// known pre-subcommand global flags stripped so e.g. `git -C dir push --force`
// matches `git push *--force*`, while `git show $(git rev-parse HEAD)` keeps
// its literal subcommand `show` fixed and does NOT false-positive on `git push` rules.
func normalizeGlobalFlagForms(prog string, words []parsedWord) [][]parsedWord {
	if len(words) < 3 {
		return nil
	}
	switch prog {
	case "git":
		return normalizeGitGlobalFlags(words)
	case "kubectl":
		return normalizeKubectlGlobalFlags(words)
	case "terraform":
		return normalizeTerraformGlobalFlags(words)
	case "doctl":
		return normalizeDoctlGlobalFlags(words)
	default:
		return nil
	}
}

func normalizeGitGlobalFlags(words []parsedWord) [][]parsedWord {
	i := 1
	var out [][]parsedWord
	hasInlineCfg := false
	var cfgWords []parsedWord
	for i < len(words) {
		w := words[i]
		if w.dynamic {
			break
		}
		a := w.text
		if !strings.HasPrefix(a, "-") {
			break
		}
		switch {
		case a == "-c":
			hasInlineCfg = true
			if i+1 < len(words) {
				cfgWords = []parsedWord{staticWord("git"), staticWord("-c"), words[i+1]}
				i += 2
			} else {
				i++
			}
		case strings.HasPrefix(a, "-c") && len(a) > 2:
			hasInlineCfg = true
			cfgWords = []parsedWord{staticWord("git"), staticWord("-c"), staticWord(a[2:])}
			i++
		case a == "--config-env":
			hasInlineCfg = true
			if i+1 < len(words) {
				cfgWords = []parsedWord{staticWord("git"), staticWord("--config-env=" + words[i+1].text)}
				i += 2
			} else {
				i++
			}
		case strings.HasPrefix(a, "--config-env="):
			hasInlineCfg = true
			cfgWords = []parsedWord{staticWord("git"), w}
			i++
		case a == "-C" || a == "--git-dir" || a == "--work-tree" || a == "--namespace" || a == "--super-prefix":
			if i+1 < len(words) {
				i += 2
			} else {
				i++
			}
		case strings.HasPrefix(a, "-C") && len(a) > 2:
			i++
		case strings.HasPrefix(a, "--git-dir=") || strings.HasPrefix(a, "--work-tree=") ||
			strings.HasPrefix(a, "--namespace=") || strings.HasPrefix(a, "--super-prefix=") ||
			a == "-p" || a == "--paginate" || a == "-P" || a == "--no-pager" ||
			a == "--bare" || a == "--no-replace-objects" || a == "--literal-pathspecs" ||
			a == "--glob-pathspecs" || a == "--noglob-pathspecs" || a == "--icase-pathspecs" ||
			a == "--no-optional-locks":
			i++
		default:
			// Unknown global flag before subcommand: stop stripping so raw matches conservatively.
			return out
		}
	}
	if hasInlineCfg && len(cfgWords) > 0 {
		out = append(out, cfgWords)
	}
	if i > 1 && i < len(words) {
		stripped := make([]parsedWord, 0, 1+len(words)-i)
		stripped = append(stripped, staticWord("git"))
		stripped = append(stripped, words[i:]...)
		out = append(out, stripped)
	}
	return out
}

func normalizeKubectlGlobalFlags(words []parsedWord) [][]parsedWord {
	i := 1
	for i < len(words) {
		w := words[i]
		if w.dynamic || !strings.HasPrefix(w.text, "-") {
			break
		}
		a := w.text
		switch {
		case a == "-n" || a == "--namespace" || a == "--context" || a == "--kubeconfig" ||
			a == "--cluster" || a == "--user" || a == "-s" || a == "--server" ||
			a == "--token" || a == "--as" || a == "--as-group" || a == "--request-timeout":
			if i+1 < len(words) {
				i += 2
			} else {
				i++
			}
		case strings.HasPrefix(a, "--namespace=") || strings.HasPrefix(a, "-n") && len(a) > 2 ||
			strings.HasPrefix(a, "--context=") || strings.HasPrefix(a, "--kubeconfig=") ||
			strings.HasPrefix(a, "--cluster=") || strings.HasPrefix(a, "--user=") ||
			strings.HasPrefix(a, "--server=") || strings.HasPrefix(a, "--token=") ||
			strings.HasPrefix(a, "--as=") || strings.HasPrefix(a, "--request-timeout=") ||
			a == "--insecure-skip-tls-verify":
			i++
		default:
			return nil
		}
	}
	if i > 1 && i < len(words) {
		stripped := make([]parsedWord, 0, 1+len(words)-i)
		stripped = append(stripped, staticWord("kubectl"))
		stripped = append(stripped, words[i:]...)
		return [][]parsedWord{stripped}
	}
	return nil
}

func normalizeTerraformGlobalFlags(words []parsedWord) [][]parsedWord {
	i := 1
	for i < len(words) {
		w := words[i]
		if w.dynamic || !strings.HasPrefix(w.text, "-") {
			break
		}
		a := w.text
		switch {
		case a == "-chdir":
			if i+1 < len(words) {
				i += 2
			} else {
				i++
			}
		case strings.HasPrefix(a, "-chdir="):
			i++
		default:
			return nil
		}
	}
	if i > 1 && i < len(words) {
		stripped := make([]parsedWord, 0, 1+len(words)-i)
		stripped = append(stripped, staticWord("terraform"))
		stripped = append(stripped, words[i:]...)
		return [][]parsedWord{stripped}
	}
	return nil
}

func normalizeDoctlGlobalFlags(words []parsedWord) [][]parsedWord {
	i := 1
	for i < len(words) {
		w := words[i]
		if w.dynamic || !strings.HasPrefix(w.text, "-") {
			break
		}
		a := w.text
		switch {
		case a == "-c" || a == "--config" || a == "--context" || a == "-t" || a == "--access-token" ||
			a == "-o" || a == "--output" || a == "--api-url":
			if i+1 < len(words) {
				i += 2
			} else {
				i++
			}
		case strings.HasPrefix(a, "--config=") || strings.HasPrefix(a, "--context=") ||
			strings.HasPrefix(a, "--access-token=") || strings.HasPrefix(a, "--output=") ||
			strings.HasPrefix(a, "--api-url=") || a == "-v" || a == "--verbose" || a == "--trace":
			i++
		default:
			return nil
		}
	}
	if i > 1 && i < len(words) {
		stripped := make([]parsedWord, 0, 1+len(words)-i)
		stripped = append(stripped, staticWord("doctl"))
		stripped = append(stripped, words[i:]...)
		return [][]parsedWord{stripped}
	}
	return nil
}
