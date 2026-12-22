package bashgate

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
)

// ---------------------------------------------------------------------------
// Positive-whitelist tables (single source of truth for runtime + tests)
// ---------------------------------------------------------------------------

// alwaysOpaqueBuiltins cannot be verified statically regardless of arguments.
var alwaysOpaqueBuiltins = map[string]bool{
	"eval":     true,
	"source":   true,
	".":        true,
	"trap":     true,
	"alias":    true,
	"enable":   true,
	"bind":     true,
	"shopt":    true,
	"fc":       true,
	"hash":     true,
	"compgen":  true,
	"complete": true,
}

// alwaysOpaqueTools are special-cased wrappers/interpreters/little-languages
// whose semantics are intentionally NOT parsed (Rulings 1 & 2): any non-info
// invocation asks as opaque.
var alwaysOpaqueTools = map[string]string{
	"awk":     "awk programs are not inspected",
	"gawk":    "awk programs are not inspected",
	"mawk":    "awk programs are not inspected",
	"nawk":    "awk programs are not inspected",
	"script":  "script runs an inner shell session and is not inspected",
	"su":      "su runs a command under another user shell and is not inspected",
	"runuser": "runuser runs a command under another user shell and is not inspected",
	"strace":  "strace wraps execution and is not inspected",
	"ltrace":  "ltrace wraps execution and is not inspected",
	"flock":   "flock wraps execution and is not inspected",
	"taskset": "taskset wraps execution and is not inspected",
	"prlimit": "prlimit wraps execution and is not inspected",
	"setarch": "setarch wraps execution and is not inspected",
	"linux32": "linux32 wraps execution and is not inspected",
	"linux64": "linux64 wraps execution and is not inspected",
	"watch":   "watch executes a command string repeatedly and is not inspected",
	"chrt":    "chrt wraps execution and is not inspected",
	"unshare": "unshare runs commands in altered namespaces and is not inspected",
	"nsenter": "nsenter enters another namespace to run commands and is not inspected",
	"chroot":  "chroot changes root before executing commands and is not inspected",
	"parallel": "parallel executes dynamic command arguments and is not inspected",
	"busybox": "busybox multi-call applets are not inspected",
	"toybox":  "toybox multi-call applets are not inspected",
	"deno":    "deno subcommands are not inspected",
	"zsh":     "shell zsh is not inspected",
	"ksh":     "shell ksh is not inspected",
	"ash":     "shell ash is not inspected",
	"csh":     "shell csh is not inspected",
	"tcsh":    "shell tcsh is not inspected",
	"fish":    "shell fish is not inspected",
	"mksh":    "shell mksh is not inspected",
	"rbash":   "shell rbash is not inspected",
}

// whitelistedShells accept ONLY `-c 'STATIC'` (exact 3 words) or a single
// script-file path plus plain arguments (and pure-info flags).
var whitelistedShells = map[string]bool{
	"sh":   true,
	"bash": true,
	"dash": true,
}

// whitelistedInterpreters accept ONLY a single script-file path plus plain
// arguments (no flags before the script) or pure-info flags.
var whitelistedInterpreters = map[string]bool{
	"python":  true,
	"python2": true,
	"python3": true,
	"node":    true,
	"nodejs":  true,
	"bun":     true,
	"perl":    true,
	"ruby":    true,
	"php":     true,
	"lua":     true,
	"luajit":  true,
}

// exactWrapperPrograms lists every transparent wrapper with an exact positive
// flag whitelist (Ruling 2). Any unlisted flag makes the command opaque.
var exactWrapperPrograms = map[string]bool{
	"env":     true,
	"sudo":    true,
	"doas":    true,
	"xargs":   true,
	"nohup":   true,
	"time":    true,
	"nice":    true,
	"ionice":  true,
	"timeout": true,
	"stdbuf":  true,
	"setsid":  true,
	"command": true,
	"builtin": true,
	"exec":    true,
}

// sedSafeOptions is the exact positive flag whitelist for sed/gsed (Ruling 1).
var sedSafeOptions = map[string]bool{
	"-n": true,
	"-E": true,
	"-r": true,
	"-e": true,
}

// findReadOnlyNoArgFlags and findReadOnlyArgFlags define the positive
// read-only predicate/option whitelist for find (Rulings 2 & 10).
var findReadOnlyNoArgFlags = map[string]bool{
	"-H": true, "-L": true, "-P": true, "-depth": true, "-d": true,
	"-daystart": true, "-follow": true, "-empty": true,
	"-readable": true, "-writable": true, "-executable": true,
	"-prune": true, "-print": true, "-print0": true, "-ls": true,
	"-mount": true, "-xdev": true,
	"-ignore_readdir_race": true, "-noignore_readdir_race": true,
	"-not": true, "-a": true, "-and": true, "-o": true, "-or": true,
	"-true": true, "-false": true, "-nouser": true, "-nogroup": true,
}

var findReadOnlyArgFlags = map[string]bool{
	"-name": true, "-iname": true, "-path": true, "-ipath": true,
	"-wholename": true, "-iwholename": true, "-regex": true, "-iregex": true,
	"-type": true, "-xtype": true, "-maxdepth": true, "-mindepth": true,
	"-size": true, "-mtime": true, "-mmin": true, "-atime": true, "-amin": true,
	"-ctime": true, "-cmin": true, "-newer": true, "-anewer": true, "-cnewer": true,
	"-perm": true, "-user": true, "-group": true, "-uid": true, "-gid": true,
	"-inum": true, "-links": true, "-samefile": true, "-lname": true, "-ilname": true,
	"-fstype": true, "-printf": true, "-regextype": true, "-D": true,
}

// cliGlobalFlagSpec defines the explicit pre-subcommand global-flag table for
// git, kubectl, terraform, and doctl (Ruling 5). Any token before the
// subcommand starting with '-' that is NOT in the table makes the command opaque.
type cliGlobalFlagSpec struct {
	noArg       map[string]bool // exact boolean flags (e.g. --no-pager)
	eqBool      map[string]bool // boolean flags also accepting =true/=false
	withArg     map[string]bool // flags taking next token or =val (e.g. -C, --git-dir)
	shortAttach map[string]bool // short 2-char flags that also accept attached value (-Cdir, -nprod)
}

var cliGlobalFlagTables = map[string]cliGlobalFlagSpec{
	"git": {
		noArg: map[string]bool{
			"-p": true, "--paginate": true, "-P": true, "--no-pager": true,
			"--bare": true, "--no-replace-objects": true, "--no-optional-locks": true,
			"--literal-pathspecs": true, "--glob-pathspecs": true,
			"--noglob-pathspecs": true, "--icase-pathspecs": true,
			"--no-advice": true, "--no-lazy-fetch": true,
		},
		withArg: map[string]bool{
			"-C": true, "--git-dir": true, "--work-tree": true,
			"--namespace": true, "--super-prefix": true, "--attr-source": true,
			"-c": true, "--config-env": true, "--exec-path": true,
		},
		shortAttach: map[string]bool{
			"-C": true, "-c": true,
		},
	},
	"kubectl": {
		noArg: map[string]bool{
			"--insecure-skip-tls-verify": true,
		},
		eqBool: map[string]bool{
			"--insecure-skip-tls-verify": true,
		},
		withArg: map[string]bool{
			"-n": true, "--namespace": true, "--context": true,
			"--kubeconfig": true, "--cluster": true, "--user": true,
			"-s": true, "--server": true, "--token": true,
			"--as": true, "--as-group": true, "--request-timeout": true,
			"--cache-dir": true, "-v": true, "--v": true,
		},
		shortAttach: map[string]bool{
			"-n": true, "-v": true,
		},
	},
	"terraform": {
		withArg: map[string]bool{
			"-chdir": true,
		},
	},
	"doctl": {
		noArg: map[string]bool{
			"-v": true, "--verbose": true, "--trace": true,
		},
		withArg: map[string]bool{
			"-c": true, "--config": true, "--context": true,
			"-t": true, "--access-token": true, "-o": true, "--output": true,
			"--api-url": true,
		},
	},
}

// allSpecialCasedPrograms returns every program name governed by the positive
// whitelist tables, sorted and deduplicated, so tests can automatically assert
// that every special-cased program rejects unlisted flags as opaque (Ruling 10).
func allSpecialCasedPrograms() []string {
	seen := map[string]bool{
		"sed": true, "gsed": true, "find": true,
		"unset": true, "mapfile": true, "readarray": true,
	}
	for k := range alwaysOpaqueBuiltins {
		seen[k] = true
	}
	for k := range alwaysOpaqueTools {
		seen[k] = true
	}
	for k := range whitelistedShells {
		seen[k] = true
	}
	for k := range whitelistedInterpreters {
		seen[k] = true
	}
	for k := range exactWrapperPrograms {
		seen[k] = true
	}
	for k := range cliGlobalFlagTables {
		seen[k] = true
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func isWhitelistedInterpreter(prog string) bool {
	if whitelistedInterpreters[prog] {
		return true
	}
	return strings.HasPrefix(prog, "python3.") || strings.HasPrefix(prog, "python2.") || strings.HasPrefix(prog, "lua5")
}

// ---------------------------------------------------------------------------
// Command inspection & positive-whitelist unwrapping
// ---------------------------------------------------------------------------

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
	if w0.hasUnquotedGlob || (w0.text != "[" && strings.ContainsAny(w0.text, "*?[]")) {
		p.failOpaque("uses a wildcard pattern in the command name")
		return
	}

	prog := filepath.Base(w0.text)

	// Ruling 4: if an earlier command or redirection in the same script wrote a
	// file, executing any path containing '/', source/'.', or a shell/interpreter
	// given a file path is opaque.
	if p.hasFileWrite && strings.Contains(w0.text, "/") {
		p.failOpaque(fmt.Sprintf("script writes files and then executes path %q in the same command", w0.text))
		return
	}

	if prog == "cd" {
		p.trackCd(words)
	}

	// 1. Always-opaque shell builtins (`eval`, `source`, `.`, `trap`, `alias`, ...).
	if alwaysOpaqueBuiltins[prog] {
		p.failOpaque(fmt.Sprintf("uses opaque shell builtin %q", prog))
		return
	}

	// 2. Bash arithmetic-sink / variable-mutation builtins (Ruling 3).
	switch prog {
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
	case "unset":
		if reason := checkUnsetBuiltin(words); reason != "" {
			p.failOpaque(reason)
			return
		}
	}

	// 3. Pure-info flags (--version / -V / --help) on special-cased programs.
	if isPureInfoInvocation(prog, words) {
		p.emitCommand(words, hasDynamicHdoc)
		return
	}

	// 4. Always-opaque tools (`awk`, `script`, `su`, `strace`, `flock`, `deno`, ...).
	if reason, ok := alwaysOpaqueTools[prog]; ok {
		p.failOpaque(reason)
		return
	}

	// 5. Exact-shape transparent wrappers (`env`, `sudo`, `doas`, `xargs`, `nohup`,
	// `time`, `nice`, `ionice`, `timeout`, `stdbuf`, `setsid`, `command`, `builtin`, `exec`).
	if exactWrapperPrograms[prog] {
		p.inspectExactWrapper(prog, words, hasPipeOrStdin, hasDynamicHdoc, unwrapDepth)
		return
	}

	// 6. Whitelisted shells (`sh`, `bash`, `dash`).
	if whitelistedShells[prog] {
		if hasPipeOrStdin {
			p.failOpaque(fmt.Sprintf("pipes or redirects standard input into shell %q", prog))
			return
		}
		p.inspectWhitelistedShell(prog, words, hasDynamicHdoc)
		return
	}

	// 7. Whitelisted code interpreters (`python*`, `node`, `nodejs`, `bun`, `perl`, `ruby`, `php`, `lua*`).
	if isWhitelistedInterpreter(prog) {
		if hasPipeOrStdin {
			p.failOpaque(fmt.Sprintf("pipes or redirects standard input into %s", prog))
			return
		}
		p.inspectWhitelistedInterpreter(prog, words, hasDynamicHdoc)
		return
	}

	// 8. `sed` / `gsed` positive whitelist (Ruling 1).
	if prog == "sed" || prog == "gsed" {
		if reason := checkSedWhitelist(prog, words); reason != "" {
			p.failOpaque(reason)
			return
		}
		p.emitCommand(words, hasDynamicHdoc)
		return
	}

	// 9. `find` positive whitelist + simple `-exec CMD ARGS {} ;|+` unwrap (Ruling 2).
	if prog == "find" {
		p.inspectFind(words, hasPipeOrStdin, hasDynamicHdoc, unwrapDepth)
		return
	}

	// 10. Global-flag table validation for `git`, `kubectl`, `terraform`, `doctl` (Ruling 5).
	if _, hasGlobalTable := cliGlobalFlagTables[prog]; hasGlobalTable {
		if _, reason := normalizeCLIGlobalFlags(prog, words); reason != "" {
			p.failOpaque(reason)
			return
		}
	}

	// 11. Track file-writing commands (Ruling 4) and sensitive control-path writes
	// AFTER evaluating whether this command itself violated write-then-run.
	p.trackFileWritingCommand(prog, words)
	if p.opaque {
		return
	}

	p.emitCommand(words, hasDynamicHdoc)
}

func (p *astExtractor) emitCommand(words []parsedWord, hasDynamicHdoc bool) {
	sc := buildSimpleCommand(words, hasDynamicHdoc)
	p.commands = append(p.commands, sc)
}

// isPureInfoInvocation matches exact 2-word `--version`, `-V`, or `--help`
// invocations on special-cased programs (never treats `python3 --version` as stdin).
func isPureInfoInvocation(prog string, words []parsedWord) bool {
	if len(words) != 2 || words[1].dynamic {
		return false
	}
	switch words[1].text {
	case "--version", "-V", "--help":
	default:
		return false
	}
	if whitelistedShells[prog] || isWhitelistedInterpreter(prog) || exactWrapperPrograms[prog] || prog == "sed" || prog == "gsed" || prog == "find" {
		return true
	}
	if _, ok := alwaysOpaqueTools[prog]; ok {
		return true
	}
	if _, ok := cliGlobalFlagTables[prog]; ok {
		return true
	}
	return false
}

// ---------------------------------------------------------------------------
// Arithmetic-sink & variable-mutation builtins (Ruling 3)
// ---------------------------------------------------------------------------

func isPlainIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if i == 0 {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_') {
				return false
			}
		} else {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
				return false
			}
		}
	}
	return true
}

func isPlainSignedDecimal(s string) bool {
	if s == "" {
		return false
	}
	i := 0
	if s[0] == '-' || s[0] == '+' {
		if len(s) == 1 {
			return false
		}
		i = 1
	}
	for ; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isPlainUnsignedDecimal(s string) bool {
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

func isStaticDuration(s string) bool {
	if s == "" {
		return false
	}
	end := len(s)
	switch s[end-1] {
	case 's', 'm', 'h', 'd':
		end--
	}
	if end == 0 {
		return false
	}
	seenDot := false
	seenDigit := false
	for i := 0; i < end; i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			seenDigit = true
		} else if c == '.' && !seenDot {
			seenDot = true
		} else {
			return false
		}
	}
	return seenDigit
}

func checkPrintfBuiltin(words []parsedWord) string {
	for i := 1; i < len(words); i++ {
		w := words[i]
		if w.dynamic {
			continue
		}
		a := w.text
		if a == "--" {
			break
		}
		if a == "-v" {
			if i+1 >= len(words) {
				return "printf -v is missing a target variable"
			}
			t := words[i+1]
			if t.dynamic || !isPlainIdent(t.text) {
				return "printf -v writes to a dynamic or non-identifier variable target"
			}
			if isExecEnvVar(t.text) {
				return fmt.Sprintf("printf -v modifies execution-affecting variable %s", t.text)
			}
			i++
			continue
		}
		if strings.HasPrefix(a, "-v") && len(a) > 2 {
			target := a[2:]
			if !isPlainIdent(target) {
				return "printf -v writes to a non-identifier variable target"
			}
			if isExecEnvVar(target) {
				return fmt.Sprintf("printf -v modifies execution-affecting variable %s", target)
			}
			continue
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			break
		}
	}
	return ""
}

func checkReadBuiltin(words []parsedWord) string {
	i := 1
	for i < len(words) {
		w := words[i]
		if w.dynamic {
			return "read uses a dynamic option or variable target"
		}
		a := w.text
		if a == "--" {
			i++
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			break
		}
		if a == "-a" {
			if i+1 >= len(words) || words[i+1].dynamic || !isPlainIdent(words[i+1].text) {
				return "read -a requires a static identifier array name"
			}
			if isExecEnvVar(words[i+1].text) {
				return fmt.Sprintf("read modifies execution-affecting variable %s", words[i+1].text)
			}
			i += 2
			continue
		}
		if a == "-d" || a == "-i" || a == "-n" || a == "-N" || a == "-p" || a == "-t" || a == "-u" {
			i += 2
			continue
		}
		i++
	}
	for ; i < len(words); i++ {
		w := words[i]
		if w.dynamic || !isPlainIdent(w.text) {
			return "read assigns to a dynamic or non-identifier variable target"
		}
		if isExecEnvVar(w.text) {
			return fmt.Sprintf("read modifies execution-affecting variable %s", w.text)
		}
	}
	return ""
}

func checkMapfileBuiltin(words []parsedWord) string {
	prog := filepath.Base(words[0].text)
	i := 1
	for i < len(words) {
		w := words[i]
		if w.dynamic {
			return fmt.Sprintf("%s uses a dynamic option or target", prog)
		}
		a := w.text
		if a == "--" {
			i++
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			break
		}
		switch a {
		case "-C":
			return fmt.Sprintf("%s -C executes a callback command", prog)
		case "-d", "-n", "-O", "-s", "-u", "-c":
			i += 2
		case "-t":
			i++
		default:
			return fmt.Sprintf("unrecognised option %q for %s", a, prog)
		}
	}
	for ; i < len(words); i++ {
		w := words[i]
		if w.dynamic || !isPlainIdent(w.text) {
			return fmt.Sprintf("%s assigns to a dynamic or non-identifier array target", prog)
		}
		if isExecEnvVar(w.text) {
			return fmt.Sprintf("%s modifies execution-affecting variable %s", prog, w.text)
		}
	}
	return ""
}

func checkUnsetBuiltin(words []parsedWord) string {
	i := 1
	for i < len(words) {
		w := words[i]
		if w.dynamic {
			return "unset uses a dynamic option or variable name"
		}
		a := w.text
		if a == "--" {
			i++
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			break
		}
		if a == "-v" {
			i++
			continue
		}
		return fmt.Sprintf("unrecognised option %q for unset", a)
	}
	for ; i < len(words); i++ {
		w := words[i]
		if w.dynamic || !isPlainIdent(w.text) {
			return "unset targets a dynamic or subscripted variable (evaluated as shell arithmetic)"
		}
		if isExecEnvVar(w.text) {
			return fmt.Sprintf("unset modifies execution-affecting variable %s", w.text)
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Exact-shape transparent wrappers (Ruling 2)
// ---------------------------------------------------------------------------

func dynamicStarWord() parsedWord {
	return parsedWord{
		text:     "$ARG",
		dynamic:  true,
		unquoted: true,
		parts:    []TmplAtom{{Kind: TmplStar}},
	}
}

func (p *astExtractor) inspectExactWrapper(prog string, words []parsedWord, hasPipeOrStdin, hasDynamicHdoc bool, unwrapDepth int) {
	switch prog {
	case "env":
		// ONLY `env [NAME=VALUE]... CMD ARGS` — NO options at all (no `--`, -i, -u, -S, -C).
		i := 1
		for i < len(words) {
			w := words[i]
			if !w.dynamic && strings.HasPrefix(w.text, "-") {
				p.failOpaque(fmt.Sprintf("env option %q is not allowed without approval", w.text))
				return
			}
			// Check for NAME=VALUE assignment.
			eq := strings.IndexByte(w.text, '=')
			if eq >= 0 {
				name := w.text[:eq]
				if eq == 0 || !isPlainIdent(name) {
					p.failOpaque("env uses a dynamic or invalid environment assignment")
					return
				}
				if w.dynamic {
					// Ensure the '=' precedes any dynamic part (variable name itself must be static).
					if !hasStaticPrefixBeforeEq(w, eq) {
						p.failOpaque("env uses a dynamic variable name")
						return
					}
				}
				if isExecEnvVar(name) {
					p.failOpaque(fmt.Sprintf("env sets execution-affecting environment variable %s", name))
					return
				}
				i++
				continue
			}
			break
		}
		if i >= len(words) {
			p.emitCommand(words, hasDynamicHdoc)
			return
		}
		p.inspectCommand(words[i:], hasPipeOrStdin, hasDynamicHdoc, unwrapDepth+1)

	case "sudo", "doas":
		// ONLY `sudo CMD ARGS` or `sudo -u USER CMD ARGS`.
		i := 1
		if i < len(words) && !words[i].dynamic && words[i].text == "-u" {
			if i+1 >= len(words) || words[i+1].dynamic || strings.HasPrefix(words[i+1].text, "-") {
				p.failOpaque(fmt.Sprintf("%s -u requires a static user name", prog))
				return
			}
			i += 2
		}
		if i >= len(words) {
			p.failOpaque(fmt.Sprintf("%s is missing an inner command", prog))
			return
		}
		if !words[i].dynamic && strings.HasPrefix(words[i].text, "-") {
			p.failOpaque(fmt.Sprintf("unrecognised option %q for %s", words[i].text, prog))
			return
		}
		p.emitCommand(words, hasDynamicHdoc)
		p.inspectCommand(words[i:], hasPipeOrStdin, hasDynamicHdoc, unwrapDepth+1)

	case "xargs":
		// ONLY flags from {-0, -r, -n N, -I STR, -P N} then CMD ARGS.
		i := 1
		for i < len(words) {
			w := words[i]
			if w.dynamic {
				p.failOpaque("xargs uses a dynamic option")
				return
			}
			a := w.text
			if !strings.HasPrefix(a, "-") || a == "-" {
				break
			}
			switch a {
			case "-0", "-r":
				i++
			case "-n", "-P":
				if i+1 >= len(words) || words[i+1].dynamic || !isPlainUnsignedDecimal(words[i+1].text) {
					p.failOpaque(fmt.Sprintf("xargs %s requires a static decimal argument", a))
					return
				}
				i += 2
			case "-I":
				if i+1 >= len(words) || words[i+1].dynamic || words[i+1].text == "" {
					p.failOpaque("xargs -I requires a static replacement string")
					return
				}
				i += 2
			default:
				p.failOpaque(fmt.Sprintf("unrecognised option %q for xargs", a))
				return
			}
		}
		if i >= len(words) {
			// Bare xargs defaults to echo with dynamic stdin arguments.
			p.emitCommand([]parsedWord{staticWord("echo"), dynamicStarWord()}, true)
			return
		}
		inner := make([]parsedWord, 0, len(words)-i+1)
		inner = append(inner, words[i:]...)
		inner = append(inner, dynamicStarWord())
		p.inspectCommand(inner, false, hasDynamicHdoc, unwrapDepth+1)

	case "nohup", "setsid", "exec", "builtin":
		// ONLY `PROG CMD ARGS` (no flags at all).
		if len(words) < 2 {
			p.failOpaque(fmt.Sprintf("%s is missing an inner command", prog))
			return
		}
		if !words[1].dynamic && strings.HasPrefix(words[1].text, "-") {
			p.failOpaque(fmt.Sprintf("unrecognised option %q for %s", words[1].text, prog))
			return
		}
		p.inspectCommand(words[1:], hasPipeOrStdin, hasDynamicHdoc, unwrapDepth+1)

	case "time":
		// ONLY `time CMD ARGS` or `time -p CMD ARGS`.
		i := 1
		if i < len(words) && !words[i].dynamic && words[i].text == "-p" {
			i++
		}
		if i >= len(words) {
			p.failOpaque("time is missing an inner command")
			return
		}
		if !words[i].dynamic && strings.HasPrefix(words[i].text, "-") {
			p.failOpaque(fmt.Sprintf("unrecognised option %q for time", words[i].text))
			return
		}
		p.inspectCommand(words[i:], hasPipeOrStdin, hasDynamicHdoc, unwrapDepth+1)

	case "nice":
		// ONLY `nice CMD ARGS` or `nice -n N CMD ARGS`.
		i := 1
		if i < len(words) && !words[i].dynamic && words[i].text == "-n" {
			if i+1 >= len(words) || words[i+1].dynamic || !isPlainSignedDecimal(words[i+1].text) {
				p.failOpaque("nice -n requires a static integer priority")
				return
			}
			i += 2
		}
		if i >= len(words) {
			p.failOpaque("nice is missing an inner command")
			return
		}
		if !words[i].dynamic && strings.HasPrefix(words[i].text, "-") {
			p.failOpaque(fmt.Sprintf("unrecognised option %q for nice", words[i].text))
			return
		}
		p.inspectCommand(words[i:], hasPipeOrStdin, hasDynamicHdoc, unwrapDepth+1)

	case "ionice":
		// ONLY `ionice [-c CLASS] [-n LEVEL] CMD ARGS`.
		i := 1
		seenC, seenN := false, false
		for i < len(words) {
			w := words[i]
			if w.dynamic || !strings.HasPrefix(w.text, "-") {
				break
			}
			if w.text == "-c" && !seenC {
				if i+1 >= len(words) || words[i+1].dynamic || !isPlainUnsignedDecimal(words[i+1].text) {
					p.failOpaque("ionice -c requires a static scheduling class")
					return
				}
				seenC = true
				i += 2
				continue
			}
			if w.text == "-n" && !seenN {
				if i+1 >= len(words) || words[i+1].dynamic || !isPlainUnsignedDecimal(words[i+1].text) {
					p.failOpaque("ionice -n requires a static priority level")
					return
				}
				seenN = true
				i += 2
				continue
			}
			p.failOpaque(fmt.Sprintf("unrecognised option %q for ionice", w.text))
			return
		}
		if i >= len(words) {
			p.failOpaque("ionice is missing an inner command")
			return
		}
		p.inspectCommand(words[i:], hasPipeOrStdin, hasDynamicHdoc, unwrapDepth+1)

	case "timeout":
		// ONLY `timeout DURATION CMD ARGS` (no flags at all).
		if len(words) < 3 {
			p.failOpaque("timeout requires a static duration and an inner command")
			return
		}
		if words[1].dynamic {
			p.failOpaque("timeout requires a static duration")
			return
		}
		if strings.HasPrefix(words[1].text, "-") {
			p.failOpaque(fmt.Sprintf("unrecognised option %q for timeout", words[1].text))
			return
		}
		if !isStaticDuration(words[1].text) {
			p.failOpaque(fmt.Sprintf("timeout duration %q is not a plain static duration", words[1].text))
			return
		}
		if !words[2].dynamic && strings.HasPrefix(words[2].text, "-") {
			p.failOpaque(fmt.Sprintf("unexpected option %q after timeout duration", words[2].text))
			return
		}
		p.inspectCommand(words[2:], hasPipeOrStdin, hasDynamicHdoc, unwrapDepth+1)

	case "stdbuf":
		// ONLY flags strictly from {-oL, -o0, -eL, -e0, -i0} then CMD ARGS.
		i := 1
		for i < len(words) {
			w := words[i]
			if w.dynamic || !strings.HasPrefix(w.text, "-") {
				break
			}
			switch w.text {
			case "-oL", "-o0", "-eL", "-e0", "-i0":
				i++
			default:
				p.failOpaque(fmt.Sprintf("unrecognised option %q for stdbuf", w.text))
				return
			}
		}
		if i >= len(words) {
			p.failOpaque("stdbuf is missing an inner command")
			return
		}
		p.inspectCommand(words[i:], hasPipeOrStdin, hasDynamicHdoc, unwrapDepth+1)

	case "command":
		// ONLY `command CMD ARGS`, `command -p CMD ARGS`, or query `command -v/-V NAME`.
		if len(words) < 2 {
			p.failOpaque("command is missing an argument")
			return
		}
		if words[1].dynamic {
			p.failOpaque("uses a variable or substitution in the command name")
			return
		}
		switch words[1].text {
		case "-v", "-V":
			if len(words) != 3 || words[2].dynamic || strings.HasPrefix(words[2].text, "-") {
				p.failOpaque(fmt.Sprintf("command %s requires a single static command name", words[1].text))
				return
			}
			p.emitCommand(words, hasDynamicHdoc)
		case "-p":
			if len(words) < 3 || (!words[2].dynamic && strings.HasPrefix(words[2].text, "-")) {
				p.failOpaque("command -p requires an inner command without extra options")
				return
			}
			p.inspectCommand(words[2:], hasPipeOrStdin, hasDynamicHdoc, unwrapDepth+1)
		default:
			if strings.HasPrefix(words[1].text, "-") {
				p.failOpaque(fmt.Sprintf("unrecognised option %q for command", words[1].text))
				return
			}
			p.inspectCommand(words[1:], hasPipeOrStdin, hasDynamicHdoc, unwrapDepth+1)
		}
	}
}

func hasStaticPrefixBeforeEq(w parsedWord, eq int) bool {
	if len(w.parts) < eq+1 {
		return false
	}
	for i := 0; i <= eq; i++ {
		if w.parts[i].Kind != TmplLit {
			return false
		}
	}
	return w.parts[eq].Ch == '='
}

// ---------------------------------------------------------------------------
// Whitelisted shells (`sh`, `bash`, `dash`) & code interpreters (Ruling 2)
// ---------------------------------------------------------------------------

func (p *astExtractor) inspectWhitelistedShell(prog string, words []parsedWord, hasDynamicHdoc bool) {
	if len(words) < 2 {
		p.failOpaque(fmt.Sprintf("interactive or standard-input %s invocation", prog))
		return
	}
	if words[1].dynamic {
		p.failOpaque(fmt.Sprintf("%s uses a dynamic option or script path", prog))
		return
	}
	// Exact shape: `sh|bash|dash -c 'STATIC'` with nothing after the script.
	if words[1].text == "-c" {
		if len(words) != 3 {
			p.failOpaque(fmt.Sprintf("%s -c with extra operands or options is not inspected", prog))
			return
		}
		if words[2].dynamic {
			p.failOpaque(fmt.Sprintf("%s -c runs a dynamic shell command string", prog))
			return
		}
		p.parseNestedInlineScript(prog, words[2].text)
		return
	}
	if strings.HasPrefix(words[1].text, "-") || strings.HasPrefix(words[1].text, "+") {
		p.failOpaque(fmt.Sprintf("unrecognised option %q for %s", words[1].text, prog))
		return
	}
	// Single script-file path plus plain arguments.
	if p.hasFileWrite {
		p.failOpaque(fmt.Sprintf("script writes files and then executes %s script %q in the same command", prog, words[1].text))
		return
	}
	p.emitCommand(words, hasDynamicHdoc)
}

func (p *astExtractor) parseNestedInlineScript(prog, script string) {
	if p.depth >= MaxRecursiveShellDepth {
		p.failOpaque(fmt.Sprintf("%s inline script nesting exceeds depth %d", prog, MaxRecursiveShellDepth))
		return
	}
	sub := parseCommandDepth(script, p.depth+1)
	if sub.Opaque {
		p.failOpaque(sub.OpaqueReason)
		return
	}
	p.commands = append(p.commands, sub.Commands...)
}

func (p *astExtractor) inspectWhitelistedInterpreter(prog string, words []parsedWord, hasDynamicHdoc bool) {
	if len(words) < 2 {
		p.failOpaque(fmt.Sprintf("interactive or standard-input %s invocation", prog))
		return
	}
	if words[1].dynamic {
		p.failOpaque(fmt.Sprintf("%s uses a dynamic option or script path", prog))
		return
	}
	if strings.HasPrefix(words[1].text, "-") {
		p.failOpaque(fmt.Sprintf("%s option %q is not allowed without approval", prog, words[1].text))
		return
	}
	if p.hasFileWrite {
		p.failOpaque(fmt.Sprintf("script writes files and then executes %s script %q in the same command", prog, words[1].text))
		return
	}
	p.emitCommand(words, hasDynamicHdoc)
}

// ---------------------------------------------------------------------------
// Positive whitelist for `sed` / `gsed` (Ruling 1)
// ---------------------------------------------------------------------------

func checkSedWhitelist(prog string, words []parsedWord) string {
	var scripts []string
	i := 1
	for i < len(words) {
		w := words[i]
		if w.dynamic {
			return fmt.Sprintf("%s uses a dynamic option or script", prog)
		}
		a := w.text
		if !strings.HasPrefix(a, "-") || a == "-" {
			break
		}
		if !sedSafeOptions[a] {
			return fmt.Sprintf("%s option %q is not allowed without approval", prog, a)
		}
		if a == "-e" {
			if i+1 >= len(words) || words[i+1].dynamic {
				return fmt.Sprintf("%s -e requires a static script expression", prog)
			}
			scripts = append(scripts, words[i+1].text)
			i += 2
			continue
		}
		i++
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
	// Reject any option-like token after the script/operands (prevents GNU getopt permutation).
	for k := i; k < len(words); k++ {
		if !words[k].dynamic && strings.HasPrefix(words[k].text, "-") && words[k].text != "-" {
			return fmt.Sprintf("unexpected option %q after %s script", words[k].text, prog)
		}
	}
	for _, sc := range scripts {
		if !isSafeWhitelistedSedScript(sc) {
			return fmt.Sprintf("%s script is outside the safe whitelist", prog)
		}
	}
	return ""
}

// isSafeWhitelistedSedScript implements Ruling 1's strict positive whitelist:
//   - Address-command forms: Np, N,Mp, N,$p, $p, Nd, N,Md, Nq (N, M decimal)
//   - Substitution form: s<D>LHS<D>RHS<D>FLAGS where D is in /|,# :@,
//     LHS and RHS contain no D, no \, no newline/CR, no ;, no {, }, [, ],
//     and FLAGS is a subset of g, i, I, p, and digits.
func isSafeWhitelistedSedScript(sc string) bool {
	if sc == "" {
		return false
	}
	if sc == "$p" {
		return true
	}
	// Check simple decimal address forms: Np, Nd, Nq, N,Mp, N,Md, N,$p.
	if sc[0] >= '0' && sc[0] <= '9' {
		last := sc[len(sc)-1]
		body := sc[:len(sc)-1]
		switch last {
		case 'q':
			return isPlainUnsignedDecimal(body)
		case 'd':
			if isPlainUnsignedDecimal(body) {
				return true
			}
			parts := strings.Split(body, ",")
			return len(parts) == 2 && isPlainUnsignedDecimal(parts[0]) && isPlainUnsignedDecimal(parts[1])
		case 'p':
			if isPlainUnsignedDecimal(body) {
				return true
			}
			parts := strings.Split(body, ",")
			return len(parts) == 2 && isPlainUnsignedDecimal(parts[0]) && (parts[1] == "$" || isPlainUnsignedDecimal(parts[1]))
		}
		return false
	}
	// Check substitution form: s<D>LHS<D>RHS<D>FLAGS
	if len(sc) < 4 || sc[0] != 's' {
		return false
	}
	delim := sc[1]
	switch delim {
	case '/', '|', ',', '#', ':', '@':
	default:
		return false
	}
	rest := sc[2:]
	idx1 := strings.IndexByte(rest, delim)
	if idx1 < 0 {
		return false
	}
	lhs := rest[:idx1]
	rest2 := rest[idx1+1:]
	idx2 := strings.IndexByte(rest2, delim)
	if idx2 < 0 {
		return false
	}
	rhs := rest2[:idx2]
	flags := rest2[idx2+1:]

	if !isSafeSedSubstBody(lhs, delim) || !isSafeSedSubstBody(rhs, delim) {
		return false
	}
	for i := 0; i < len(flags); i++ {
		f := flags[i]
		if f != 'g' && f != 'i' && f != 'I' && f != 'p' && !(f >= '0' && f <= '9') {
			return false
		}
	}
	return true
}

func isSafeSedSubstBody(s string, delim byte) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == delim || c == '\\' || c == '\n' || c == '\r' || c == ';' ||
			c == '{' || c == '}' || c == '[' || c == ']' {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// `find` positive whitelist & simple `-exec CMD ARGS {} ;|+` unwrap (Ruling 2)
// ---------------------------------------------------------------------------

func (p *astExtractor) inspectFind(words []parsedWord, hasPipeOrStdin, hasDynamicHdoc bool, unwrapDepth int) {
	expectVal := false
	hasDelete := false
	var execInner [][]parsedWord

	for i := 1; i < len(words); i++ {
		w := words[i]
		if expectVal {
			expectVal = false
			continue
		}
		if w.dynamic {
			p.failOpaque("find uses a variable or substitution in an expression or action position")
			return
		}
		a := w.text
		switch a {
		case "-execdir", "-ok", "-okdir":
			p.failOpaque(fmt.Sprintf("find %s executes commands and is not inspected", a))
			return
		case "-fprint", "-fprint0", "-fprintf", "-fls":
			p.failOpaque(fmt.Sprintf("find %s writes directly to files", a))
			return
		case "-delete":
			// Ruling 2: -delete asks via the StarterPreset (`find * -delete*`).
			hasDelete = true
			continue
		case "-exec":
			// Unwrap ONLY the exact simple shape: `-exec CMD [ARGS...] {} ;` or `+`.
			end := -1
			for j := i + 1; j < len(words); j++ {
				if !words[j].dynamic && (words[j].text == ";" || words[j].text == "+") {
					end = j
					break
				}
			}
			if end < i+3 {
				p.failOpaque("find -exec must match the simple `CMD [ARGS...] {} ;|+` shape")
				return
			}
			if words[end-1].dynamic || words[end-1].text != "{}" {
				p.failOpaque("find -exec must end with a standalone `{}` placeholder before `;` or `+`")
				return
			}
			// Reject `{}` appearing inside earlier tokens (including CMD).
			cmdWords := make([]parsedWord, 0, end-i-1)
			for j := i + 1; j < end-1; j++ {
				if !words[j].dynamic && strings.Contains(words[j].text, "{}") {
					p.failOpaque("find -exec embeds `{}` inside a command or argument token")
					return
				}
				cmdWords = append(cmdWords, words[j])
			}
			cmdWords = append(cmdWords, dynamicStarWord())
			execInner = append(execInner, cmdWords)
			i = end
			continue
		}
		if findReadOnlyArgFlags[a] {
			expectVal = true
			continue
		}
		if findReadOnlyNoArgFlags[a] {
			continue
		}
		if strings.HasPrefix(a, "-O") && len(a) == 3 && a[2] >= '0' && a[2] <= '3' {
			continue
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			p.failOpaque(fmt.Sprintf("unrecognised option or action %q for find", a))
			return
		}
	}

	if len(execInner) > 0 {
		for _, inner := range execInner {
			p.inspectCommand(inner, false, hasDynamicHdoc, unwrapDepth+1)
			if p.opaque {
				return
			}
		}
		if !hasDelete {
			return
		}
	}
	p.emitCommand(words, hasDynamicHdoc)
}

// ---------------------------------------------------------------------------
// Global-flag normalization tables for git, kubectl, terraform, doctl (Ruling 5)
// ---------------------------------------------------------------------------

// normalizeCLIGlobalFlags validates every pre-subcommand flag against the
// program's explicit global-flag table (returning an opaque reason on any
// unlisted flag) and returns canonical word forms with benign global flags
// stripped (plus canonical `git -c ...` / `git --config-env=...` /
// `git --exec-path=...` forms when present).
func normalizeCLIGlobalFlags(prog string, words []parsedWord) ([][]parsedWord, string) {
	spec, ok := cliGlobalFlagTables[prog]
	if !ok || len(words) < 2 {
		return nil, ""
	}
	var out [][]parsedWord
	i := 1
	for i < len(words) {
		w := words[i]
		if w.dynamic {
			// Dynamic token before subcommand: stop stripping so raw template
			// (e.g. `git <*> ...`) matches conservatively via GlobIntersectsTemplate.
			break
		}
		a := w.text
		if !strings.HasPrefix(a, "-") || a == "-" {
			break
		}
		if spec.noArg[a] {
			i++
			continue
		}
		if eq := strings.IndexByte(a, '='); eq > 0 {
			flag := a[:eq]
			if spec.eqBool[flag] {
				val := a[eq+1:]
				if val == "true" || val == "false" {
					i++
					continue
				}
				return nil, fmt.Sprintf("unrecognised global option %q for %s", a, prog)
			}
			if spec.withArg[flag] {
				if prog == "git" && (flag == "--config-env" || flag == "--exec-path") {
					out = append(out, []parsedWord{staticWord("git"), w})
				}
				i++
				continue
			}
			return nil, fmt.Sprintf("unrecognised global option %q for %s", a, prog)
		}
		if spec.withArg[a] {
			if i+1 >= len(words) {
				return nil, fmt.Sprintf("%s global option %q is missing its argument", prog, a)
			}
			if prog == "git" {
				switch a {
				case "-c":
					out = append(out, []parsedWord{staticWord("git"), staticWord("-c"), words[i+1]})
				case "--config-env":
					out = append(out, []parsedWord{staticWord("git"), staticWord("--config-env=" + words[i+1].text)})
				case "--exec-path":
					out = append(out, []parsedWord{staticWord("git"), staticWord("--exec-path=" + words[i+1].text)})
				}
			}
			i += 2
			continue
		}
		// Short attached value (e.g. `-C/workspace`, `-calias.x=...`, `-nprod`, `-v0`).
		if len(a) > 2 && !strings.HasPrefix(a, "--") && spec.shortAttach[a[:2]] {
			if prog == "git" && a[:2] == "-c" {
				out = append(out, []parsedWord{staticWord("git"), staticWord("-c"), staticWord(a[2:])})
			}
			i++
			continue
		}
		return nil, fmt.Sprintf("unrecognised global option %q for %s", a, prog)
	}
	if i > 1 && i < len(words) {
		stripped := make([]parsedWord, 0, 1+len(words)-i)
		stripped = append(stripped, staticWord(prog))
		stripped = append(stripped, words[i:]...)
		out = append(out, stripped)
	}
	return out, ""
}
