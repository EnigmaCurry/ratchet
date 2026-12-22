package bashgate

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
)

// ---------------------------------------------------------------------------
// Safe Subset Declarative Tables (single source of truth for runtime + tests)
// ---------------------------------------------------------------------------

// allowedSyntaxNodeNames lists the exact mvdan.cc/sh/v3/syntax concrete Node
// struct names accepted by the Safe Subset AST walker in eval.go. Every other
// exported syntax.Node type hits walkNode's default branch and fails opaque.
var allowedSyntaxNodeNames = map[string]bool{
	"File":        true,
	"Stmt":        true,
	"Comment":     true,
	"BinaryCmd":   true,
	"CallExpr":    true,
	"DeclClause":  true,
	"IfClause":    true,
	"WhileClause": true,
	"ForClause":   true,
	"WordIter":    true,
	"CaseClause":  true,
	"CaseItem":    true,
	"Block":       true,
	"Subshell":    true,
	"Assign":      true,
	"Redirect":    true,
	"Word":        true,
	"Lit":         true,
	"SglQuoted":   true,
	"DblQuoted":   true,
	"ParamExp":    true,
	"CmdSubst":    true,
}

// bashBuiltins is the complete sorted list of GNU bash builtins from
// `bash -c 'compgen -b | sort'` on the sandbox image (verified by
// TestBashBuiltinsTableMatchesBash). Any builtin NOT in allowedBashBuiltins
// is unconditionally opaque (Safe Subset (f)).
var bashBuiltins = []string{
	".", ":", "[", "alias", "bg", "bind", "break", "builtin", "caller", "cd",
	"command", "compgen", "complete", "compopt", "continue", "declare", "dirs",
	"disown", "echo", "enable", "eval", "exec", "exit", "export", "false", "fc",
	"fg", "getopts", "hash", "help", "history", "jobs", "kill", "let", "local",
	"logout", "mapfile", "popd", "printf", "pushd", "pwd", "read", "readarray",
	"readonly", "return", "set", "shift", "shopt", "source", "suspend", "test",
	"times", "trap", "true", "type", "typeset", "ulimit", "umask", "unalias",
	"unset", "wait",
}

// allowedBashBuiltins is the exact Safe Subset (f) allow-list of bash builtins.
var allowedBashBuiltins = map[string]bool{
	":":      true,
	"[":      true,
	"cd":     true,
	"echo":   true,
	"exit":   true,
	"export": true,
	"false":  true,
	"printf": true,
	"pwd":    true,
	"return": true,
	"test":   true,
	"true":   true,
}

var opaqueBashBuiltins = func() map[string]bool {
	m := make(map[string]bool, len(bashBuiltins))
	for _, b := range bashBuiltins {
		if !allowedBashBuiltins[b] {
			m[b] = true
		}
	}
	return m
}()

// alwaysOpaquePrograms lists every shell, execution wrapper, and little
// language that runs other commands or code (Safe Subset (g)): ZERO unwrapping;
// every invocation is unconditionally opaque.
var alwaysOpaquePrograms = map[string]string{
	// Shells
	"sh":    "runs commands through shell sh",
	"bash":  "runs commands through shell bash",
	"dash":  "runs commands through shell dash",
	"zsh":   "runs commands through shell zsh",
	"ksh":   "runs commands through shell ksh",
	"ash":   "runs commands through shell ash",
	"csh":   "runs commands through shell csh",
	"tcsh":  "runs commands through shell tcsh",
	"fish":  "runs commands through shell fish",
	"mksh":  "runs commands through shell mksh",
	"rbash": "runs commands through shell rbash",
	// Execution wrappers
	"env":      "runs another command through env",
	"sudo":     "runs another command through sudo",
	"doas":     "runs another command through doas",
	"su":       "runs another command through su",
	"runuser":  "runs another command through runuser",
	"xargs":    "runs another command through xargs",
	"parallel": "runs another command through parallel",
	"nohup":    "runs another command through nohup",
	"time":     "runs another command through time",
	"nice":     "runs another command through nice",
	"ionice":   "runs another command through ionice",
	"timeout":  "runs another command through timeout",
	"stdbuf":   "runs another command through stdbuf",
	"setsid":   "runs another command through setsid",
	"script":   "runs an inner shell session through script",
	"strace":   "runs another command through strace",
	"ltrace":   "runs another command through ltrace",
	"flock":    "runs another command through flock",
	"taskset":  "runs another command through taskset",
	"prlimit":  "runs another command through prlimit",
	"setarch":  "runs another command through setarch",
	"linux32":  "runs another command through linux32",
	"linux64":  "runs another command through linux64",
	"watch":    "runs a command repeatedly through watch",
	"chrt":     "runs another command through chrt",
	"unshare":  "runs another command in altered namespaces through unshare",
	"nsenter":  "runs another command in another namespace through nsenter",
	"chroot":   "runs another command under chroot",
	"busybox":  "runs multi-call applets through busybox",
	"toybox":   "runs multi-call applets through toybox",
	// Little languages & runtimes
	"awk":  "awk programs are not inspected",
	"gawk": "awk programs are not inspected",
	"mawk": "awk programs are not inspected",
	"nawk": "awk programs are not inspected",
	"deno": "deno subcommands are not inspected",
}

// whitelistedInterpreters accept ONLY `INTERP FILE [args...]` (static non-flag
// FILE, no piped/redirected stdin) or 2-word pure-info flags (--version/-V/--help).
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

func isWhitelistedInterpreter(prog string) bool {
	if whitelistedInterpreters[prog] {
		return true
	}
	return strings.HasPrefix(prog, "python3.") || strings.HasPrefix(prog, "python2.") || strings.HasPrefix(prog, "lua5")
}

// sedSafeOptions is the exact positive flag whitelist for sed/gsed (Safe Subset (h)).
var sedSafeOptions = map[string]bool{
	"-n": true,
	"-E": true,
	"-r": true,
	"-e": true,
}

// findReadOnlyNoArgFlags and findReadOnlyArgFlags define the positive
// read-only predicate/option whitelist for find (Safe Subset (g), (h)).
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
// git, kubectl, terraform, and doctl (Safe Subset (i)). Every token before the
// subcommand must be static and in the table; any dynamic or unlisted token
// makes the command opaque.
type cliGlobalFlagSpec struct {
	noArg       map[string]bool
	eqBool      map[string]bool
	withArg     map[string]bool
	shortAttach map[string]bool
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
		},
		shortAttach: map[string]bool{
			"-C": true,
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

// allSpecialCasedPrograms returns every program/builtin governed by the Safe
// Subset tables, sorted and deduplicated, so tests can automatically assert
// that every one of them rejects unlisted flags as opaque.
func allSpecialCasedPrograms() []string {
	seen := map[string]bool{
		"sed": true, "gsed": true, "find": true,
		"printf": true, "exit": true, "return": true, "export": true, "test": true,
	}
	for k := range opaqueBashBuiltins {
		seen[k] = true
	}
	for k := range alwaysOpaquePrograms {
		seen[k] = true
	}
	for k := range whitelistedInterpreters {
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

// ---------------------------------------------------------------------------
// Command inspection (Safe Subset (e)-(j), zero unwrapping)
// ---------------------------------------------------------------------------

func (p *astExtractor) inspectCommand(words []parsedWord, hasPipeOrStdin, hasDynamicHdoc bool) {
	if p.opaque || len(words) == 0 {
		return
	}
	w0 := words[0]
	if w0.dynamic {
		p.failOpaque("uses a variable or substitution in the command name")
		return
	}
	if strings.TrimSpace(w0.text) == "" {
		p.failOpaque("has an empty command name")
		return
	}
	if w0.hasUnquotedGlob || (w0.text != "[" && strings.ContainsAny(w0.text, "*?[]")) {
		p.failOpaque("uses a wildcard pattern in the command name")
		return
	}

	prog := filepath.Base(w0.text)
	hasSlash := strings.Contains(w0.text, "/")

	// 1. Opaque bash builtins (every builtin from compgen -b minus the 12 allowed).
	if opaqueBashBuiltins[prog] {
		p.failOpaque(fmt.Sprintf("uses opaque shell builtin %q", prog))
		return
	}

	// 2. Always-opaque shells, exec wrappers, and little languages (Safe Subset (g)).
	if reason, ok := alwaysOpaquePrograms[prog]; ok {
		p.failOpaque(reason)
		return
	}

	// 3. Allowed builtins with Safe Subset (f) guards.
	switch prog {
	case "cd":
		p.trackCd(words)
	case "exit", "return":
		if reason := checkExitReturnBuiltin(prog, words); reason != "" {
			p.failOpaque(reason)
			return
		}
	case "test", "[":
		if reason := checkTestBuiltin(prog, words); reason != "" {
			p.failOpaque(reason)
			return
		}
	case "printf":
		if reason := checkPrintfBuiltin(words); reason != "" {
			p.failOpaque(reason)
			return
		}
	case "export":
		// Plain `export NAME=word` is parsed as *syntax.DeclClause; reaching
		// CallExpr means `export` was quoted/escaped/path-prefixed (e.g.
		// `"export" FOO=$X`), which disables bash's declaration-builtin rules
		// and enables word-splitting into arbitrary variable assignments.
		p.failOpaque("quoted or escaped export is not allowed without approval")
		return
	}

	// 4. Pure-info flags (--version / -V / --help) on whitelisted interpreters,
	// sed/gsed, find, and global-flag CLIs (requires no piped/redirected stdin).
	if !hasPipeOrStdin && isPureInfoInvocation(prog, words) {
		p.recordExecutedCommand(words, hasSlash, false)
		p.emitCommand(words, hasDynamicHdoc)
		return
	}

	// 5. Whitelisted code interpreters (Safe Subset (g)): ONLY `INTERP FILE [args]`
	// with no flags before FILE and no piped/redirected stdin.
	if isWhitelistedInterpreter(prog) {
		if hasPipeOrStdin {
			p.failOpaque(fmt.Sprintf("pipes or redirects standard input into %s", prog))
			return
		}
		if len(words) < 2 {
			p.failOpaque(fmt.Sprintf("interactive or standard-input %s invocation", prog))
			return
		}
		if words[1].dynamic {
			p.failOpaque(fmt.Sprintf("%s uses a dynamic option or script path", prog))
			return
		}
		if words[1].text == "" || strings.HasPrefix(words[1].text, "-") {
			p.failOpaque(fmt.Sprintf("%s option %q is not allowed without approval", prog, words[1].text))
			return
		}
		p.recordExecutedCommand(words, hasSlash, true)
		p.emitCommand(words, hasDynamicHdoc)
		return
	}

	// 6. `sed` / `gsed` static-only positive whitelist (Safe Subset (h)).
	if prog == "sed" || prog == "gsed" {
		if reason := checkSedWhitelist(prog, words); reason != "" {
			p.failOpaque(reason)
			return
		}
		p.recordExecutedCommand(words, hasSlash, false)
		p.emitCommand(words, hasDynamicHdoc)
		return
	}

	// 7. `find` static-only read-only predicate whitelist (Safe Subset (g), (h)).
	if prog == "find" {
		if reason := checkFindWhitelist(words); reason != "" {
			p.failOpaque(reason)
			return
		}
		p.recordExecutedCommand(words, hasSlash, false)
		p.emitCommand(words, hasDynamicHdoc)
		return
	}

	// 8. Shape-checked transport & archive programs (`tar`, `rsync`, `ssh`,
	// `scp`, `sftp`, `curl`, `wget`): static option tokens + GNU long-option
	// prefix matching for execution/config flags (F11).
	switch prog {
	case "tar", "rsync", "ssh", "scp", "sftp", "curl", "wget":
		if reason := checkTransportProgram(prog, words); reason != "" {
			p.failOpaque(reason)
			return
		}
	}

	// 9. `git` with -c / --config-env / --exec-path anywhere is opaque (Safe Subset (g)).
	if prog == "git" {
		if reason := checkGitDangerousFlagsAnywhere(words); reason != "" {
			p.failOpaque(reason)
			return
		}
	}

	// 10. Static-only pre-subcommand global-flag table for git/kubectl/terraform/doctl (Safe Subset (i)).
	if _, hasGlobalTable := cliGlobalFlagTables[prog]; hasGlobalTable {
		if _, reason := normalizeCLIGlobalFlags(prog, words); reason != "" {
			p.failOpaque(reason)
			return
		}
	}

	p.recordExecutedCommand(words, hasSlash, false)
	p.emitCommand(words, hasDynamicHdoc)
}

func (p *astExtractor) recordExecutedCommand(words []parsedWord, hasSlash, isInterpWithFile bool) {
	p.totalCmds++
	if !isStaticCdCommand(words) {
		p.nonStaticCdCmds++
	}
	if hasSlash || isInterpWithFile {
		if !p.hasPathOrInterpRun {
			p.hasPathOrInterpRun = true
			p.pathOrInterpName = words[0].text
		}
	}
}

func (p *astExtractor) emitCommand(words []parsedWord, hasDynamicHdoc bool) {
	p.commands = append(p.commands, buildSimpleCommand(words, hasDynamicHdoc))
}

func isPureInfoInvocation(prog string, words []parsedWord) bool {
	if len(words) != 2 || words[1].dynamic {
		return false
	}
	switch words[1].text {
	case "--version", "-V", "--help":
	default:
		return false
	}
	if isWhitelistedInterpreter(prog) || prog == "sed" || prog == "gsed" || prog == "find" {
		return true
	}
	_, ok := cliGlobalFlagTables[prog]
	return ok
}

// ---------------------------------------------------------------------------
// Allowed builtin guards (Safe Subset (f))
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

func checkExitReturnBuiltin(prog string, words []parsedWord) string {
	if len(words) == 1 {
		return ""
	}
	if len(words) != 2 || words[1].dynamic || !isPlainUnsignedDecimal(words[1].text) {
		return fmt.Sprintf("%s requires no operand or a single static exit code", prog)
	}
	return ""
}

// checkPrintfBuiltin enforces Safe Subset (f): printf's FIRST argument MUST be
// a static literal not starting with '-' (closing -v and dynamic option bypasses).
func checkPrintfBuiltin(words []parsedWord) string {
	if len(words) < 2 {
		return "printf is missing a format string"
	}
	if words[1].dynamic {
		return "printf uses a dynamic format or option argument"
	}
	if strings.HasPrefix(words[1].text, "-") {
		return fmt.Sprintf("printf option %q is not allowed without approval", words[1].text)
	}
	return ""
}

// Allowed string and file test operators for `test` and `[` (Safe Subset (f)).
// Explicitly excludes arithmetic/subscript sinks: -v, -R, -eq, -ne, -lt, -le, -gt, -ge.
var allowedTestUnaryOps = map[string]bool{
	"-b": true, "-c": true, "-d": true, "-e": true, "-f": true, "-g": true,
	"-G": true, "-h": true, "-k": true, "-L": true, "-n": true, "-N": true,
	"-O": true, "-p": true, "-r": true, "-s": true, "-S": true, "-t": true,
	"-u": true, "-w": true, "-x": true, "-z": true,
}

var allowedTestBinaryOps = map[string]bool{
	"=": true, "==": true, "!=": true, "<": true, ">": true,
	"-nt": true, "-ot": true, "-ef": true,
}

func checkTestBuiltin(prog string, words []parsedWord) string {
	args := words[1:]
	if prog == "[" {
		if len(args) == 0 || args[len(args)-1].dynamic || args[len(args)-1].text != "]" {
			return "[ is missing a static closing ']'"
		}
		args = args[:len(args)-1]
	}
	if len(args) == 0 {
		return ""
	}
	// Reject unquoted dynamic expansions, $@, and unquoted globs in test/[
	// because word splitting or globbing can inject operators (e.g. -v) at runtime.
	for _, w := range args {
		if w.unquoted || w.hasMultiWordParam {
			return fmt.Sprintf("%s uses an unquoted expansion or $@ that may split into operators", prog)
		}
		if w.hasUnquotedGlob {
			return fmt.Sprintf("%s uses an unquoted wildcard that may expand into operators", prog)
		}
	}
	tp := &testParser{args: args}
	if !tp.parseOr() || tp.pos != len(tp.args) {
		if tp.reason != "" {
			return tp.reason
		}
		return fmt.Sprintf("%s uses an unsupported or dynamic test operator", prog)
	}
	return ""
}

type testParser struct {
	args   []parsedWord
	pos    int
	reason string
}

func (tp *testParser) isStatic(i int, val string) bool {
	return i < len(tp.args) && !tp.args[i].dynamic && tp.args[i].text == val
}

func (tp *testParser) parseOr() bool {
	if !tp.parseAnd() {
		return false
	}
	for tp.isStatic(tp.pos, "-o") {
		tp.pos++
		if !tp.parseAnd() {
			return false
		}
	}
	return true
}

func (tp *testParser) parseAnd() bool {
	if !tp.parseNot() {
		return false
	}
	for tp.isStatic(tp.pos, "-a") {
		tp.pos++
		if !tp.parseNot() {
			return false
		}
	}
	return true
}

func (tp *testParser) parseNot() bool {
	if tp.isStatic(tp.pos, "!") {
		// Standalone "!" with no following expression tests string non-emptiness.
		if tp.pos+1 == len(tp.args) {
			tp.pos++
			return true
		}
		tp.pos++
		return tp.parseNot()
	}
	return tp.parsePrimary()
}

func (tp *testParser) parsePrimary() bool {
	rem := len(tp.args) - tp.pos
	if rem <= 0 {
		return false
	}
	// Parenthesized group: ( expr )
	if tp.isStatic(tp.pos, "(") && rem >= 3 {
		tp.pos++
		if !tp.parseOr() {
			return false
		}
		if !tp.isStatic(tp.pos, ")") {
			return false
		}
		tp.pos++
		return true
	}
	// Binary test: VALUE OP VALUE (check before unary so e.g. `-f = -f` parses cleanly).
	if rem >= 3 {
		op := tp.args[tp.pos+1]
		if !op.dynamic && allowedTestBinaryOps[op.text] {
			tp.pos += 3
			return true
		}
		if !op.dynamic && (op.text == "-eq" || op.text == "-ne" || op.text == "-lt" || op.text == "-le" || op.text == "-gt" || op.text == "-ge") {
			tp.reason = fmt.Sprintf("test numeric operator %q is not allowed without approval", op.text)
			return false
		}
		// Reject a dynamic token in binary-operator position (when not followed by -a/-o/`)`).
		if op.dynamic {
			tp.reason = "test uses a dynamic operator"
			return false
		}
	}
	// Unary test: OP VALUE
	if rem >= 2 {
		op := tp.args[tp.pos]
		if op.dynamic {
			// A dynamic token followed by -a, -o, or ')' is a single-operand string test.
			if tp.isStatic(tp.pos+1, "-a") || tp.isStatic(tp.pos+1, "-o") || tp.isStatic(tp.pos+1, ")") {
				tp.pos++
				return true
			}
			tp.reason = "test uses a dynamic operator"
			return false
		}
		if allowedTestUnaryOps[op.text] {
			tp.pos += 2
			return true
		}
		if op.text == "-v" || op.text == "-R" {
			tp.reason = fmt.Sprintf("test %s evaluates variable subscripts as shell arithmetic", op.text)
			return false
		}
		if strings.HasPrefix(op.text, "-") && !tp.isStatic(tp.pos+1, "-a") && !tp.isStatic(tp.pos+1, "-o") && !tp.isStatic(tp.pos+1, ")") {
			tp.reason = fmt.Sprintf("test operator %q is not allowed without approval", op.text)
			return false
		}
	}
	// Single-operand non-empty string test (e.g. `[ "$X" ]`).
	tp.pos++
	return true
}

// ---------------------------------------------------------------------------
// Static-only positive whitelist for `sed` / `gsed` (Safe Subset (h))
// ---------------------------------------------------------------------------

func checkSedWhitelist(prog string, words []parsedWord) string {
	// Safe Subset (h): EVERY argument of sed must be a static literal (no dynamic words or unquoted globs).
	for _, w := range words[1:] {
		if w.dynamic || w.hasUnquotedGlob {
			return fmt.Sprintf("%s with dynamic or wildcard arguments is not inspected", prog)
		}
	}
	var scripts []string
	i := 1
	for i < len(words) {
		a := words[i].text
		if !strings.HasPrefix(a, "-") || a == "-" {
			break
		}
		if !sedSafeOptions[a] {
			return fmt.Sprintf("%s option %q is not allowed without approval", prog, a)
		}
		if a == "-e" {
			if i+1 >= len(words) {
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
		scripts = append(scripts, words[i].text)
		i++
	}
	for k := i; k < len(words); k++ {
		if strings.HasPrefix(words[k].text, "-") && words[k].text != "-" {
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

// isSafeWhitelistedSedScript accepts ONLY anchored:
//   - Address forms: Np, N,Mp, N,$p, $p, Nd, N,Md, Nq (N, M decimal)
//   - Substitution: s<D>LHS<D>RHS<D>FLAGS where D is in /|,# :@ (no space),
//     LHS and RHS contain no D, \, newline/CR, ;, {, }, [, ],
//     and FLAGS is a subset of g, i, I, p, and digits.
func isSafeWhitelistedSedScript(sc string) bool {
	if sc == "" {
		return false
	}
	if sc == "$p" {
		return true
	}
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
// Static-only whitelist for `find` (Safe Subset (g), (h); zero -exec unwrap)
// ---------------------------------------------------------------------------

func checkFindWhitelist(words []parsedWord) string {
	// Safe Subset (h): EVERY argument of find must be a static literal (no dynamic words or unquoted globs).
	for _, w := range words[1:] {
		if w.dynamic || w.hasUnquotedGlob {
			return "find with dynamic or wildcard arguments is not inspected"
		}
	}
	expectVal := false
	for i := 1; i < len(words); i++ {
		if expectVal {
			expectVal = false
			continue
		}
		a := words[i].text
		switch a {
		case "-exec", "-execdir", "-ok", "-okdir":
			return fmt.Sprintf("find %s executes another command and is not inspected", a)
		case "-fprint", "-fprint0", "-fprintf", "-fls":
			return fmt.Sprintf("find %s writes directly to files", a)
		case "-delete":
			// Passes through so StarterPreset (`find * -delete*`) asks.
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
			return fmt.Sprintf("unrecognised option or action %q for find", a)
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Shape-checked archive & transport programs (F11) & GNU long-option prefixes
// ---------------------------------------------------------------------------

// matchesLongOptPrefix reports whether token matches any unambiguous GNU
// getopt_long prefix of fullOpt (at least minPrefix), with or without "=value".
func matchesLongOptPrefix(token, fullOpt, minPrefix string) bool {
	opt := token
	if eq := strings.IndexByte(opt, '='); eq >= 0 {
		opt = opt[:eq]
	}
	return strings.HasPrefix(opt, minPrefix) && strings.HasPrefix(fullOpt, opt)
}

func hasShortFlagChar(token, chars string) bool {
	if len(token) < 2 || token[0] != '-' || token[1] == '-' {
		return false
	}
	return strings.ContainsAny(token[1:], chars)
}

// checkTransportProgram enforces Safe Subset (h) / F11 on tar, rsync, ssh,
// scp, sftp, curl, and wget: every option token (everything before "--") must
// be static, and execution/config options (including GNU long-option prefix
// abbreviations) fail opaque.
func checkTransportProgram(prog string, words []parsedWord) string {
	for i := 1; i < len(words); i++ {
		w := words[i]
		if !w.dynamic && !w.hasUnquotedGlob && w.text == "--" {
			break
		}
		if w.dynamic || w.hasUnquotedGlob {
			return fmt.Sprintf("%s uses a dynamic or wildcard argument before '--'", prog)
		}
		a := w.text
		switch prog {
		case "tar":
			if hasShortFlagChar(a, "IF") || (i == 1 && !strings.HasPrefix(a, "-") && strings.ContainsAny(a, "IF")) {
				return fmt.Sprintf("tar option %q can execute an arbitrary command", a)
			}
			if matchesLongOptPrefix(a, "--checkpoint-action", "--checkpoint-a") ||
				matchesLongOptPrefix(a, "--to-command", "--to-c") ||
				matchesLongOptPrefix(a, "--use-compress-program", "--use-c") ||
				matchesLongOptPrefix(a, "--rsh-command", "--rsh-c") ||
				matchesLongOptPrefix(a, "--info-script", "--info-s") ||
				matchesLongOptPrefix(a, "--new-volume-script", "--new-v") {
				return fmt.Sprintf("tar option %q can execute an arbitrary command", a)
			}
		case "rsync":
			if hasShortFlagChar(a, "e") ||
				matchesLongOptPrefix(a, "--rsh", "--rsh") ||
				matchesLongOptPrefix(a, "--rsync-path", "--rsync-p") {
				return fmt.Sprintf("rsync option %q specifies a custom remote shell or program", a)
			}
		case "ssh", "scp", "sftp":
			if hasShortFlagChar(a, "oFJS") {
				return fmt.Sprintf("%s option %q can configure command execution or jump hosts", prog, a)
			}
		case "curl":
			if hasShortFlagChar(a, "K") || matchesLongOptPrefix(a, "--config", "--conf") {
				return fmt.Sprintf("curl option %q loads options from an external config file", a)
			}
		case "wget":
			if hasShortFlagChar(a, "Ke") ||
				matchesLongOptPrefix(a, "--config", "--conf") ||
				matchesLongOptPrefix(a, "--use-askpass", "--use-a") ||
				matchesLongOptPrefix(a, "--execute", "--exec") {
				return fmt.Sprintf("wget option %q can load external config or execute an askpass helper", a)
			}
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Global-flag tables for git, kubectl, terraform, doctl (Safe Subset (g), (i))
// ---------------------------------------------------------------------------

// checkGitDangerousFlagsAnywhere enforces Safe Subset (g): git with -c,
// --config-env, or --exec-path (including abbreviated GNU prefixes) anywhere is opaque.
func checkGitDangerousFlagsAnywhere(words []parsedWord) string {
	for _, w := range words[1:] {
		if w.dynamic {
			continue
		}
		a := w.text
		if a == "-c" || (strings.HasPrefix(a, "-c") && !strings.HasPrefix(a, "--")) ||
			matchesLongOptPrefix(a, "--config-env", "--config-e") ||
			matchesLongOptPrefix(a, "--exec-path", "--exec-p") {
			return fmt.Sprintf("git %q can configure arbitrary command execution", a)
		}
	}
	return ""
}

// normalizeCLIGlobalFlags enforces Safe Subset (i): EVERY token before the
// subcommand MUST be static and in the program's explicit table; any dynamic
// or unlisted pre-subcommand token makes the command opaque.
func normalizeCLIGlobalFlags(prog string, words []parsedWord) ([][]parsedWord, string) {
	spec, ok := cliGlobalFlagTables[prog]
	if !ok || len(words) < 2 {
		return nil, ""
	}
	i := 1
	for i < len(words) {
		w := words[i]
		if w.dynamic || w.hasUnquotedGlob {
			return nil, fmt.Sprintf("%s uses a dynamic or wildcard token before the subcommand", prog)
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
				i++
				continue
			}
			return nil, fmt.Sprintf("unrecognised global option %q for %s", a, prog)
		}
		if spec.withArg[a] {
			if i+1 >= len(words) {
				return nil, fmt.Sprintf("%s global option %q is missing its argument", prog, a)
			}
			if words[i+1].dynamic || words[i+1].hasUnquotedGlob {
				return nil, fmt.Sprintf("%s global option %q uses a dynamic or wildcard argument", prog, a)
			}
			i += 2
			continue
		}
		if len(a) > 2 && !strings.HasPrefix(a, "--") && spec.shortAttach[a[:2]] {
			i++
			continue
		}
		return nil, fmt.Sprintf("unrecognised global option %q for %s", a, prog)
	}
	if i > 1 && i < len(words) {
		stripped := make([]parsedWord, 0, 1+len(words)-i)
		stripped = append(stripped, staticWord(prog))
		stripped = append(stripped, words[i:]...)
		return [][]parsedWord{stripped}, ""
	}
	return nil, ""
}
