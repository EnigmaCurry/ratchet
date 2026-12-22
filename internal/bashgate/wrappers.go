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
			"-C": true, "--namespace": true, "--super-prefix": true,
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
			"--cluster": true, "--user": true,
			"-s": true, "--server": true, "--token": true,
			"--as": true, "--as-group": true, "--request-timeout": true,
			"-v": true, "--v": true,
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
			"--context": true,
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
	for k := range transportOptionAllowLists {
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

	// 1. Disallowed bash builtins (every builtin from compgen -b minus the 12 allowed).
	if opaqueBashBuiltins[prog] {
		p.failOpaque(fmt.Sprintf("uses the shell builtin %q, which this mode does not read", prog))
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

	// 8. Positive option allow-lists for archive & transport programs (Ruling A):
	// tar, rsync, ssh, scp, sftp, curl, wget. Any unlisted or abbreviated option asks.
	if spec, isTransport := transportOptionAllowLists[prog]; isTransport {
		if reason := checkOptionAllowList(prog, words[1:], spec); reason != "" {
			p.failOpaque(reason)
			return
		}
	}

	// 9. Static-only pre-subcommand global-flag table for git/kubectl/terraform/doctl (Safe Subset (i)),
	// plus per-subcommand positive option allow-lists for git (Ruling B).
	if _, hasGlobalTable := cliGlobalFlagTables[prog]; hasGlobalTable {
		if _, reason := normalizeCLIGlobalFlags(prog, words); reason != "" {
			p.failOpaque(reason)
			return
		}
		if prog == "git" {
			if reason := checkGitPostSubcommand(words); reason != "" {
				p.failOpaque(reason)
				return
			}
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
// Positive option allow-lists for transport/archive programs (Ruling A) and
// git subcommands (Rulings B, H, R6-B1, R6-B2)
// ---------------------------------------------------------------------------

// optionAllowSpec models three distinct option arity classes (R6-B2) so
// zero-arg and optional-`=`-only options can NEVER skip the following token:
//   - NoArg:  `--opt` / `-x` only (never `=value`, never consumes next word)
//   - ReqArg: `--opt VAL` / `--opt=VAL` / `-x VAL` / `-xVAL` (consumes next word when bare)
//   - OptArg: `--opt` / `--opt=VAL` / `-x` / `-xVAL` ONLY (never consumes next word)
type optionAllowSpec struct {
	shortNoArg     string          // allowed single-letter flags taking no argument
	shortReqArg    string          // allowed single-letter flags requiring an argument (next word or attached)
	shortOptArg    string          // allowed single-letter flags taking an optional ATTACHED argument only (never next word)
	longNoArg      map[string]bool // exact full long options taking no argument
	longReqArg     map[string]bool // exact full long options requiring an argument (next word or "=value")
	longOptArg     map[string]bool // exact full long options taking optional "=value" ONLY (never next word)
	legacyFirst    bool            // tar: allow argv[1] without leading '-' if all letters in shortNoArg/shortReqArg
	stopAfterPos   int             // 0 = scan all words before '--'; 2 = ssh: scan past destination (pos 1) until remote command (pos 2)
	allowCountDash bool            // git log: allow standalone -<digits> count shorthand (e.g. -10, -100)
}

func wordSet(items ...string) map[string]bool {
	m := make(map[string]bool, len(items))
	for _, s := range items {
		m[s] = true
	}
	return m
}

// isSafeSingleWordValue reports whether w is guaranteed by bash to expand to
// at most one word without word-splitting, brace expansion, or globbing (R6-B1).
// Static literals and fully double-quoted expansions (e.g. "$MSG", "--grep=$TERM")
// pass; unquoted expansions, braces, $@/$*, and unquoted globs fail.
func isSafeSingleWordValue(w parsedWord) bool {
	return !w.hasUnquotedExp && !w.hasBrace && !w.hasMultiWordParam && !w.hasUnquotedGlob
}

// isPlainOperandGlob reports whether w is a plain unquoted glob operand (e.g.
// `*.go`, `src/*`) with no unquoted expansion, brace, or $@/$*, and not
// starting with a literal '-'.
func isPlainOperandGlob(w parsedWord) bool {
	if !w.hasUnquotedGlob || w.hasUnquotedExp || w.hasBrace || w.hasMultiWordParam {
		return false
	}
	if len(w.parts) > 0 && w.parts[0].Kind == TmplLit && w.parts[0].Ch == '-' {
		return false
	}
	return true
}

// hasSafeStaticNonDashPrefix reports whether a single-word dynamic token begins
// with a static literal character other than '-' (e.g. "HEAD~$N", "https://$HOST/api"),
// so it can never expand to a word starting with '-'.
func hasSafeStaticNonDashPrefix(w parsedWord) bool {
	if !isSafeSingleWordValue(w) {
		return false
	}
	return len(w.parts) > 0 && w.parts[0].Kind == TmplLit && w.parts[0].Ch != '-'
}

// matchesStaticShortAttachedPrefix reports whether a single-word dynamic token
// starts with static '-' + zero or more shortNoArg letters + one shortReqArg or
// shortOptArg letter (e.g. `git commit -m"$MSG"`, `curl -H"$HDR"`).
func matchesStaticShortAttachedPrefix(w parsedWord, spec optionAllowSpec) bool {
	if len(w.parts) < 2 || w.parts[0].Kind != TmplLit || w.parts[0].Ch != '-' {
		return false
	}
	if w.parts[1].Kind != TmplLit || w.parts[1].Ch == '-' {
		return false
	}
	for i := 1; i < len(w.parts); i++ {
		if w.parts[i].Kind != TmplLit {
			return false
		}
		r := w.parts[i].Ch
		if strings.ContainsRune(spec.shortNoArg, r) {
			continue
		}
		if strings.ContainsRune(spec.shortReqArg, r) || strings.ContainsRune(spec.shortOptArg, r) {
			return true
		}
		return false
	}
	return false
}

func isDashDigits(s string) bool {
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

func rejectUnsafeOptionValue(prog string, w parsedWord) string {
	if w.hasBrace {
		return fmt.Sprintf("%s uses brace expansion in an option value", prog)
	}
	if w.hasUnquotedExp || w.hasMultiWordParam {
		return fmt.Sprintf("%s uses an unquoted or multi-word expansion in an option value", prog)
	}
	if w.hasUnquotedGlob {
		return fmt.Sprintf("%s uses a wildcard in an option value", prog)
	}
	return fmt.Sprintf("%s uses an unsafe dynamic option value", prog)
}

// checkOptionAllowList validates args against an exact three-class positive
// option allow list (Rulings A, B, H, R6-B1, R6-B2) in ONE unified place for
// both git and all transport/archive programs.
//
// Before a literal `--`:
//   - Any word that may expand to multiple words (unquoted expansion, brace
//     expansion, $@/$*) asks everywhere (option position, option value, or operand).
//   - Fully double-quoted single-word expansions are allowed as the value of an
//     allowed arg-taking option (`-m "$MSG"`, `--grep="$TERM"`, `-m"$MSG"`),
//     or as a free operand ONLY when prefixed by a static non-'-' literal
//     (`"HEAD~$N"`, `"https://$HOST/api"`). A standalone `"$VAR"` operand asks
//     unless it appears after `--`.
//   - Plain unquoted globs (`*.go`, `src/*`) are allowed as free operands (not
//     starting with `-`, not as option values, not as `tar` legacy first arg,
//     not as `ssh` host).
//   - Long options must match an exact full name (GNU abbreviations ask).
//   - Only longReqArg/shortReqArg consume the next word; longNoArg/longOptArg/
//     shortNoArg/shortOptArg NEVER skip the next token.
func checkOptionAllowList(prog string, args []parsedWord, spec optionAllowSpec) string {
	posCount := 0
	for i := 0; i < len(args); i++ {
		w := args[i]
		if !w.dynamic && !w.hasUnquotedGlob && w.text == "--" {
			break
		}
		if w.dynamic || w.hasUnquotedGlob {
			// For programs with positional option termination (ssh: destination + remote
			// command), every word before the remote command must be static (no expansion,
			// glob, or brace).
			if spec.stopAfterPos > 0 {
				if w.hasBrace {
					return fmt.Sprintf("%s uses brace expansion before the remote command", prog)
				}
				if w.hasUnquotedGlob {
					return fmt.Sprintf("%s uses a wildcard before the remote command", prog)
				}
				return fmt.Sprintf("%s uses a variable or substitution before the remote command", prog)
			}
			if isSafeSingleWordValue(w) {
				// 1. `--exact-arg-opt=<single-word-value>`
				if eq := strings.IndexByte(w.text, '='); eq > 2 && hasStaticPrefixBeforeEq(w, eq) {
					opt := w.text[:eq]
					if spec.longReqArg[opt] || spec.longOptArg[opt] {
						continue
					}
					return fmt.Sprintf("unrecognised option %q for %s", opt, prog)
				}
				// 2. `-<shortNoArg*><shortArg><single-word-value>`
				if matchesStaticShortAttachedPrefix(w, spec) {
					continue
				}
				// 3. Free operand with static non-'-' prefix (e.g. "HEAD~$N", "https://$HOST/api").
				if !(spec.legacyFirst && i == 0) && hasSafeStaticNonDashPrefix(w) {
					continue
				}
			}
			// 4. Plain operand glob (e.g. `git add *.go`, `tar -czf a.tgz src/*`).
			if !(spec.legacyFirst && i == 0) && isPlainOperandGlob(w) {
				continue
			}
			if w.hasBrace {
				return fmt.Sprintf("%s uses brace expansion before '--'", prog)
			}
			if w.hasUnquotedExp || w.hasMultiWordParam {
				return fmt.Sprintf("%s uses an unquoted or multi-word expansion before '--'", prog)
			}
			if w.hasUnquotedGlob {
				return fmt.Sprintf("%s uses a wildcard in option position", prog)
			}
			return fmt.Sprintf("%s uses a variable or substitution that could begin with '-'", prog)
		}

		a := w.text
		// Legacy tar first-argument keyletter cluster (e.g. `tar czf out.tar dir`).
		if spec.legacyFirst && i == 0 && !strings.HasPrefix(a, "-") && a != "" {
			argCount := 0
			for _, r := range a {
				if strings.ContainsRune(spec.shortNoArg, r) {
					continue
				}
				if strings.ContainsRune(spec.shortReqArg, r) {
					argCount++
					continue
				}
				return fmt.Sprintf("unrecognised option %q for %s", a, prog)
			}
			for k := 0; k < argCount; k++ {
				if i+1 >= len(args) {
					return fmt.Sprintf("%s option %q is missing its argument", prog, a)
				}
				i++
				if !isSafeSingleWordValue(args[i]) {
					return rejectUnsafeOptionValue(prog, args[i])
				}
				if !args[i].dynamic && strings.HasPrefix(args[i].text, "-") && args[i].text != "-" {
					return fmt.Sprintf("unexpected option %q as argument for %s", args[i].text, prog)
				}
			}
			continue
		}

		if !strings.HasPrefix(a, "-") || a == "-" {
			if spec.stopAfterPos > 0 {
				posCount++
				if posCount >= spec.stopAfterPos {
					break
				}
			}
			continue
		}

		// Standalone numeric count shorthand (e.g. `git log -10 --oneline`).
		if spec.allowCountDash && isDashDigits(a) {
			continue
		}

		// Long option: `--full-name` or `--full-name=value` (exact full name ONLY).
		if strings.HasPrefix(a, "--") {
			if eq := strings.IndexByte(a, '='); eq >= 0 {
				opt := a[:eq]
				if spec.longReqArg[opt] || spec.longOptArg[opt] {
					continue
				}
				return fmt.Sprintf("unrecognised option %q for %s", opt, prog)
			}
			if spec.longNoArg[a] || spec.longOptArg[a] {
				continue
			}
			if spec.longReqArg[a] {
				if i+1 >= len(args) {
					return fmt.Sprintf("%s option %q is missing its argument", prog, a)
				}
				i++
				if !isSafeSingleWordValue(args[i]) {
					return rejectUnsafeOptionValue(prog, args[i])
				}
				continue
			}
			return fmt.Sprintf("unrecognised option %q for %s", a, prog)
		}

		// Short option or bundled short options: `-x`, `-xyz`, `-xVAL`.
		runes := []rune(a[1:])
		for ri, r := range runes {
			if strings.ContainsRune(spec.shortNoArg, r) {
				continue
			}
			if strings.ContainsRune(spec.shortOptArg, r) {
				// Optional attached argument only (e.g. `-U`, `-U3`, `-M50%`); NEVER consumes next word.
				break
			}
			if strings.ContainsRune(spec.shortReqArg, r) {
				if ri+1 < len(runes) {
					// Remaining characters in this token are the attached value.
					break
				}
				if i+1 >= len(args) {
					return fmt.Sprintf("%s option -%c is missing its argument", prog, r)
				}
				i++
				if spec.stopAfterPos > 0 && (args[i].dynamic || args[i].hasUnquotedGlob) {
					return fmt.Sprintf("%s uses a variable, wildcard, or brace before the remote command", prog)
				}
				if !isSafeSingleWordValue(args[i]) {
					return rejectUnsafeOptionValue(prog, args[i])
				}
				break
			}
			return fmt.Sprintf("unrecognised option -%c for %s", r, prog)
		}
	}
	return ""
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

// transportOptionAllowLists defines the positive option allow lists for
// archive and transport programs (Ruling A). Any option outside these tables
// (including GNU long-option abbreviations) asks for approval.
var transportOptionAllowLists = map[string]optionAllowSpec{
	"tar": {
		shortNoArg:  "cxtvzjJpmkO",
		shortReqArg: "fC",
		longNoArg: wordSet(
			"--create", "--extract", "--get", "--list", "--verbose",
			"--gzip", "--gunzip", "--bzip2", "--xz", "--zstd",
			"--preserve-permissions", "--same-permissions", "--keep-old-files",
			"--to-stdout", "--no-same-owner", "--no-same-permissions",
			"--numeric-owner", "--one-file-system", "--dereference",
			"--ignore-zeros", "--version", "--help",
		),
		longReqArg:  wordSet("--file", "--directory", "--strip-components", "--exclude"),
		legacyFirst: true,
	},
	"rsync": {
		shortNoArg: "avzrqnPcuhHtpgoilxSW",
		longNoArg: wordSet(
			"--archive", "--verbose", "--compress", "--recursive", "--quiet",
			"--dry-run", "--progress", "--partial", "--checksum", "--update",
			"--human-readable", "--hard-links", "--times", "--perms", "--group",
			"--owner", "--links", "--one-file-system", "--sparse", "--whole-file",
			"--itemize-changes", "--mkpath", "--stats", "--version", "--help",
		),
		longReqArg: wordSet(
			"--exclude", "--include", "--bwlimit", "--port",
			"--timeout", "--contimeout", "--info", "--out-format",
		),
	},
	"ssh": {
		// OpenSSH parses options after destination (pos 1) until '--' or the remote
		// command (pos 2); every word before pos 2 must be static.
		shortNoArg:   "46CNnqtTvV",
		shortReqArg:  "ilp",
		longNoArg:    wordSet("--version", "--help"),
		stopAfterPos: 2,
	},
	"scp": {
		shortNoArg:  "46BCpqrv",
		shortReqArg: "iPl",
	},
	"sftp": {
		shortNoArg:  "46aCpqrv",
		shortReqArg: "iPl",
	},
	"curl": {
		// -c/--cookie-jar and -D/--dump-header intentionally excluded (write secondary files).
		shortNoArg:  "sSLfIiGvk46ONq",
		shortReqArg: "XHduomAwb",
		longNoArg: wordSet(
			"--silent", "--show-error", "--location", "--fail", "--fail-with-body",
			"--head", "--include", "--get", "--verbose", "--insecure",
			"--ipv4", "--ipv6", "--remote-name", "--no-buffer", "--compressed",
			"--http1.1", "--http2", "--disable", "--version", "--help",
		),
		longReqArg: wordSet(
			"--request", "--header", "--data", "--data-raw", "--data-binary",
			"--data-urlencode", "--json", "--user", "--output", "--max-time",
			"--connect-timeout", "--retry", "--retry-delay", "--user-agent",
			"--write-out", "--cookie", "--referer", "--resolve",
		),
	},
	"wget": {
		shortNoArg:  "qcvNSV46",
		shortReqArg: "OPtTU",
		longNoArg: wordSet(
			"--quiet", "--continue", "--verbose", "--timestamping",
			"--server-response", "--spider", "--no-check-certificate",
			"--no-clobber", "--no-directories", "--no-parent", "--no-verbose",
			"--inet4-only", "--inet6-only", "--content-disposition",
			"--version", "--help",
		),
		longReqArg: wordSet(
			"--output-document", "--directory-prefix", "--tries", "--timeout",
			"--read-timeout", "--connect-timeout", "--user-agent", "--header",
			"--method", "--body-data", "--post-data", "--limit-rate", "--wait",
		),
	},
}

// gitSubcommandAllowLists defines the positive three-class option allow lists
// for the 34 everyday git subcommands (Rulings B, H, R6-B2). Every longReqArg /
// shortReqArg entry is empirically verified against real git by
// TestOptionAllowListsArityMatchesRealBinaries.
var gitSubcommandAllowLists = map[string]optionAllowSpec{
	"status": {
		shortNoArg: "sbuvz",
		longNoArg: wordSet(
			"--short", "--branch", "--long", "--verbose",
			"--ahead-behind", "--no-ahead-behind",
			"--renames", "--no-renames", "--show-stash", "--null", "--help",
		),
		longOptArg: wordSet("--porcelain", "--untracked-files", "--ignored", "--ignore-submodules", "--column"),
	},
	"diff": {
		shortNoArg:  "pqswWbR0123",
		shortOptArg: "UM",
		longNoArg: wordSet(
			"--cached", "--staged", "--numstat", "--shortstat", "--summary",
			"--name-only", "--name-status", "--patch", "--no-patch", "--raw", "--check",
			"--no-color", "--ignore-space-change",
			"--ignore-all-space", "--ignore-blank-lines", "--no-ext-diff", "--no-textconv",
			"--no-index", "--quiet", "--exit-code", "--full-index", "--binary",
			"--histogram", "--patience", "--minimal", "--compact-summary", "--dirstat",
			"--submodule", "--function-context", "--help",
		),
		longReqArg: wordSet("--diff-filter", "--src-prefix", "--dst-prefix", "--inter-hunk-context"),
		longOptArg: wordSet(
			"--unified", "--stat", "--color", "--word-diff",
			"--find-renames", "--find-copies", "--relative", "--ignore-submodules",
		),
	},
	"log": {
		shortNoArg:     "pqms",
		shortReqArg:    "nSG",
		allowCountDash: true,
		longNoArg: wordSet(
			"--oneline", "--stat", "--numstat", "--shortstat", "--name-only", "--name-status",
			"--patch", "--no-patch", "--graph", "--no-decorate",
			"--all", "--branches", "--tags", "--remotes", "--first-parent",
			"--merges", "--no-merges", "--reverse", "--follow",
			"--abbrev-commit", "--no-abbrev-commit", "--topo-order", "--date-order",
			"--author-date-order", "--no-color", "--parents", "--boundary",
			"--left-right", "--cherry-pick", "--cherry-mark", "--no-ext-diff", "--no-textconv",
			"--help",
		),
		longReqArg: wordSet(
			"--max-count", "--skip", "--since", "--after", "--until", "--before",
			"--author", "--committer", "--grep", "--date", "--diff-filter",
		),
		longOptArg: wordSet("--format", "--pretty", "--decorate", "--color"),
	},
	"show": {
		shortNoArg:  "pqms",
		shortOptArg: "UM",
		longNoArg: wordSet(
			"--stat", "--numstat", "--shortstat", "--name-only", "--name-status",
			"--patch", "--no-patch", "--oneline", "--quiet", "--no-color",
			"--abbrev-commit", "--no-ext-diff", "--no-textconv", "--help",
		),
		longReqArg: wordSet("--date", "--diff-filter"),
		longOptArg: wordSet("--format", "--pretty", "--unified", "--color"),
	},
	"add": {
		shortNoArg: "AvnfuN",
		longNoArg: wordSet(
			"--all", "--update", "--verbose", "--dry-run", "--force",
			"--intent-to-add", "--refresh", "--ignore-errors", "--ignore-missing",
			"--renormalize", "--sparse", "--help",
		),
		longReqArg: wordSet("--chmod"),
	},
	"commit": {
		shortNoArg:  "avqns",
		shortReqArg: "mF",
		shortOptArg: "S",
		longNoArg: wordSet(
			"--all", "--amend", "--no-edit", "--verbose", "--quiet", "--dry-run",
			"--allow-empty", "--allow-empty-message", "--no-verify", "--signoff",
			"--no-gpg-sign", "--short", "--branch", "--porcelain",
			"--long", "--status", "--no-status", "--only", "--include", "--help",
		),
		longReqArg: wordSet("--message", "--file", "--author", "--date", "--fixup", "--squash", "--reuse-message"),
		longOptArg: wordSet("--gpg-sign"),
	},
	"branch": {
		shortNoArg:  "avrlfmdDMq",
		shortReqArg: "u",
		longNoArg: wordSet(
			"--all", "--verbose", "--remotes", "--list", "--show-current",
			"--delete", "--force", "--move", "--copy",
			"--track", "--no-track", "--unset-upstream",
			"--quiet", "--no-color", "--help",
		),
		longReqArg: wordSet("--set-upstream-to", "--sort", "--format"),
		longOptArg: wordSet("--merged", "--no-merged", "--contains", "--no-contains", "--points-at", "--abbrev", "--color"),
	},
	"checkout": {
		shortNoArg:  "fqm",
		shortReqArg: "bB",
		longNoArg: wordSet(
			"--force", "--quiet", "--detach", "--merge", "--ours", "--theirs",
			"--track", "--no-track", "--guess", "--no-guess",
			"--recurse-submodules", "--no-recurse-submodules", "--help",
		),
		longReqArg: wordSet("--orphan", "--conflict"),
	},
	"switch": {
		shortNoArg:  "dfqm",
		shortReqArg: "cC",
		longNoArg: wordSet(
			"--detach", "--force", "--quiet", "--merge", "--track", "--no-track",
			"--guess", "--no-guess", "--discard-changes", "--help",
		),
		longReqArg: wordSet("--create", "--force-create", "--orphan", "--conflict"),
	},
	"restore": {
		shortNoArg:  "SWq",
		shortReqArg: "s",
		longNoArg:   wordSet("--staged", "--worktree", "--quiet", "--ours", "--theirs", "--merge", "--help"),
		longReqArg:  wordSet("--source", "--conflict"),
	},
	"merge": {
		shortNoArg:  "qvn",
		shortReqArg: "msX",
		longNoArg: wordSet(
			"--no-ff", "--ff-only", "--ff", "--squash", "--no-commit", "--commit",
			"--no-edit", "--abort", "--continue", "--quit", "--stat", "--no-stat",
			"--quiet", "--verbose", "--allow-unrelated-histories", "--no-verify",
			"--signoff", "--help",
		),
		longReqArg: wordSet("--message", "--strategy", "--strategy-option"),
	},
	"rebase": {
		shortNoArg: "qv",
		longNoArg: wordSet(
			"--continue", "--abort", "--skip", "--quit", "--autostash", "--no-autostash",
			"--ff", "--no-ff", "--force-rebase", "--keep-base", "--stat", "--no-stat",
			"--quiet", "--verbose", "--autosquash", "--no-autosquash",
			"--update-refs", "--root", "--help",
		),
		longReqArg: wordSet("--onto", "--strategy", "--strategy-option"),
	},
	"fetch": {
		shortNoArg:  "afpqtvn",
		shortReqArg: "j",
		longNoArg: wordSet(
			"--all", "--append", "--atomic", "--dry-run", "--force", "--multiple",
			"--prune", "--prune-tags", "--tags", "--no-tags", "--quiet", "--verbose",
			"--progress", "--no-progress", "--unshallow", "--update-shallow",
			"--no-recurse-submodules", "--help",
		),
		longReqArg: wordSet("--depth", "--shallow-since", "--shallow-exclude", "--jobs", "--refmap"),
	},
	"pull": {
		shortNoArg:  "fqvr",
		shortReqArg: "sX",
		longNoArg: wordSet(
			"--no-rebase", "--ff", "--no-ff", "--ff-only", "--squash",
			"--no-commit", "--commit", "--no-edit", "--autostash", "--no-autostash",
			"--all", "--force", "--prune", "--tags", "--no-tags", "--quiet", "--verbose",
			"--stat", "--no-stat", "--allow-unrelated-histories", "--help",
		),
		longReqArg: wordSet("--depth", "--strategy", "--strategy-option"),
		longOptArg: wordSet("--rebase"),
	},
	"push": {
		// -f / -d / --force / --force-with-lease / --mirror / --delete / --prune remain
		// readable so StarterPreset rules match them explicitly.
		shortNoArg: "dfquvn",
		longNoArg: wordSet(
			"--all", "--mirror", "--tags", "--dry-run", "--force",
			"--force-if-includes", "--delete", "--prune",
			"--set-upstream", "--quiet", "--verbose", "--progress", "--no-progress",
			"--atomic", "--no-verify", "--follow-tags", "--help",
		),
		longReqArg: wordSet("--push-option", "--repo"),
		longOptArg: wordSet("--force-with-lease"),
	},
	"clone": {
		shortNoArg:  "qvnls",
		shortReqArg: "ob",
		longNoArg: wordSet(
			"--quiet", "--verbose", "--progress", "--no-progress", "--no-checkout",
			"--bare", "--mirror", "--local", "--no-hardlinks", "--shared",
			"--single-branch", "--no-single-branch", "--no-tags",
			"--shallow-submodules", "--recurse-submodules", "--sparse", "--help",
		),
		longReqArg: wordSet("--origin", "--branch", "--depth", "--shallow-since", "--shallow-exclude", "--jobs", "--filter", "--reference"),
	},
	"stash": {
		shortNoArg:  "quka",
		shortReqArg: "m",
		longNoArg: wordSet(
			"--include-untracked", "--all", "--keep-index", "--no-keep-index",
			"--quiet", "--index", "--staged", "--stat", "--help",
		),
		longReqArg: wordSet("--message"),
	},
	"tag": {
		shortNoArg:  "alfdvns",
		shortReqArg: "mF",
		longNoArg: wordSet(
			"--annotate", "--list", "--force", "--delete", "--verify",
			"--sign", "--no-sign", "--help",
		),
		longReqArg: wordSet("--message", "--file", "--sort", "--format", "--cleanup"),
		longOptArg: wordSet("--merged", "--no-merged", "--contains", "--no-contains", "--points-at"),
	},
	"remote": {
		shortNoArg: "v",
		longNoArg:  wordSet("--verbose", "--tags", "--no-tags", "--dry-run", "--prune", "--push", "--add", "--delete", "--all", "--help"),
	},
	"reset": {
		shortNoArg: "q",
		longNoArg:  wordSet("--soft", "--mixed", "--hard", "--merge", "--keep", "--quiet", "--help"),
	},
	"rev-parse": {
		shortNoArg: "q",
		longNoArg: wordSet(
			"--verify", "--quiet", "--symbolic",
			"--symbolic-full-name", "--show-toplevel", "--show-prefix", "--show-cdup",
			"--git-dir", "--git-common-dir", "--is-inside-work-tree",
			"--is-inside-git-dir", "--is-bare-repository", "--all", "--help",
		),
		longOptArg: wordSet("--short", "--abbrev-ref", "--branches", "--tags", "--remotes"),
	},
	"ls-files": {
		shortNoArg: "cdmoktuvz",
		longNoArg: wordSet(
			"--cached", "--deleted", "--modified", "--others", "--ignored",
			"--stage", "--unmerged", "--killed", "--directory",
			"--no-empty-directory", "--exclude-standard", "--full-name",
			"--error-unmatch", "--help",
		),
		longReqArg: wordSet("--exclude"),
	},
	"ls-remote": {
		shortNoArg: "htq",
		longNoArg:  wordSet("--heads", "--tags", "--refs", "--quiet", "--exit-code", "--get-url", "--symref", "--help"),
		longReqArg: wordSet("--sort"),
	},
	"describe": {
		shortNoArg: "f",
		longNoArg: wordSet(
			"--all", "--tags", "--contains", "--exact-match", "--always",
			"--long", "--first-parent", "--help",
		),
		longReqArg: wordSet("--candidates", "--match", "--exclude"),
		longOptArg: wordSet("--abbrev", "--dirty", "--broken"),
	},
	"blame": {
		shortNoArg:  "bflnswe",
		shortReqArg: "L",
		shortOptArg: "M",
		longNoArg: wordSet(
			"--root", "--show-stats", "--show-email", "--show-name", "--show-number",
			"--porcelain", "--line-porcelain", "--incremental",
			"--color-lines", "--color-by-age", "--help",
		),
		longReqArg: wordSet("--since"),
		longOptArg: wordSet("--abbrev"),
	},
	"grep": {
		shortNoArg:  "inlvqhHFEGPzw",
		shortReqArg: "eABCm",
		longNoArg: wordSet(
			"--cached", "--untracked", "--no-index", "--ignore-case", "--invert-match",
			"--line-number", "--files-with-matches", "--files-without-match",
			"--count", "--quiet", "--heading", "--break", "--full-name",
			"--word-regexp", "--fixed-strings", "--extended-regexp",
			"--basic-regexp", "--perl-regexp", "--only-matching",
			"--no-color", "--and", "--or", "--not", "--all-match", "--help",
		),
		longReqArg: wordSet("--max-count", "--max-depth", "--before-context", "--after-context", "--context", "--threads"),
		longOptArg: wordSet("--color"),
	},
	"init": {
		shortNoArg:  "q",
		shortReqArg: "b",
		longNoArg:   wordSet("--quiet", "--bare", "--help"),
		longReqArg:  wordSet("--initial-branch", "--object-format"),
	},
	"config": {
		// Strict Ruling H: ONLY read-only --get NAME, --get-all NAME, or --list/-l
		// (with optional --global/--local/--system).
		shortNoArg: "l",
		longNoArg:  wordSet("--get", "--get-all", "--list", "--local", "--global", "--system", "--help"),
	},
	"mv": {
		shortNoArg: "fknv",
		longNoArg:  wordSet("--force", "--dry-run", "--verbose", "--help"),
	},
	"rm": {
		shortNoArg: "frnq",
		longNoArg:  wordSet("--force", "--dry-run", "--cached", "--ignore-unmatch", "--quiet", "--sparse", "--help"),
	},
	"clean": {
		shortNoArg: "dfnqxX",
		longNoArg:  wordSet("--force", "--dry-run", "--quiet", "--help"),
	},
	"cherry-pick": {
		shortNoArg:  "nxs",
		shortReqArg: "m",
		longNoArg: wordSet(
			"--continue", "--abort", "--skip", "--quit", "--no-commit",
			"--signoff", "--ff", "--allow-empty", "--keep-redundant-commits", "--help",
		),
		longReqArg: wordSet("--mainline", "--strategy", "--strategy-option"),
	},
	"revert": {
		shortNoArg: "ns",
		longNoArg: wordSet(
			"--no-edit", "--no-commit", "--continue", "--abort", "--skip",
			"--quit", "--signoff", "--help",
		),
		longReqArg: wordSet("--mainline", "--strategy", "--strategy-option"),
	},
	"worktree": {
		shortNoArg: "fqv",
		longNoArg:  wordSet("--force", "--porcelain", "--quiet", "--verbose", "--dry-run", "--help"),
		longReqArg: wordSet("--reason", "--expire"),
	},
}

var allowedGitWorktreeSubactions = map[string]bool{
	"list": true, "lock": true, "unlock": true, "move": true,
	"remove": true, "prune": true, "repair": true,
}

// checkGitPostSubcommand enforces Rulings B & H after normalizeCLIGlobalFlags
// has verified every pre-subcommand token. Any subcommand not in
// gitSubcommandAllowLists (including git submodule, filter-branch, bisect,
// difftool, mergetool, web--browse, instaweb, daemon, send-email, credential*,
// hook, archive, and user aliases) asks for approval.
func checkGitPostSubcommand(words []parsedWord) string {
	subIdx := findCLISubcommandIndex("git", words)
	if subIdx < 0 || subIdx >= len(words) {
		return ""
	}
	subcmd := words[subIdx].text
	rest := words[subIdx+1:]

	spec, ok := gitSubcommandAllowLists[subcmd]
	if !ok {
		return fmt.Sprintf("git subcommand %q is not in the safe allow list", subcmd)
	}
	if reason := checkOptionAllowList("git "+subcmd, rest, spec); reason != "" {
		return reason
	}
	// Ruling H: git config is readable ONLY as --get NAME, --get-all NAME, or
	// --list/-l (with optional --global/--local/--system) or --help.
	if subcmd == "config" {
		hasGet := false
		hasList := false
		hasHelp := false
		positionals := 0
		afterDash := false
		for _, w := range rest {
			if !afterDash && !w.dynamic && !w.hasUnquotedGlob && w.text == "--" {
				afterDash = true
				continue
			}
			if !afterDash && !w.dynamic && strings.HasPrefix(w.text, "-") {
				switch w.text {
				case "--get", "--get-all":
					hasGet = true
				case "--list", "-l":
					hasList = true
				case "--help":
					hasHelp = true
				case "--global", "--local", "--system":
				default:
					return fmt.Sprintf("git config option %q is not allowed without approval", w.text)
				}
				continue
			}
			positionals++
		}
		if hasHelp {
			return ""
		}
		if hasGet && hasList {
			return "git config combines conflicting read modes"
		}
		if hasList {
			if positionals != 0 {
				return "git config --list does not accept extra arguments without approval"
			}
			return ""
		}
		if hasGet {
			if positionals != 1 {
				return "git config --get requires a single key name without approval"
			}
			return ""
		}
		return "git config is only readable with --get, --get-all, or --list"
	}
	// Ruling H: git worktree add (and any unknown/dynamic sub-action) asks.
	if subcmd == "worktree" {
		for _, w := range rest {
			if !w.dynamic && w.text == "--help" {
				return ""
			}
			if !w.dynamic && strings.HasPrefix(w.text, "-") {
				continue
			}
			if w.dynamic || !allowedGitWorktreeSubactions[w.text] {
				return fmt.Sprintf("git worktree %q is not allowed without approval", w.text)
			}
			return ""
		}
		return "git worktree requires an explicit safe sub-action"
	}
	return ""
}

// findCLISubcommandIndex returns the index of the subcommand token after
// validated pre-subcommand global flags (or -1 if none).
func findCLISubcommandIndex(prog string, words []parsedWord) int {
	spec, ok := cliGlobalFlagTables[prog]
	if !ok || len(words) < 2 {
		return -1
	}
	i := 1
	for i < len(words) {
		a := words[i].text
		if !strings.HasPrefix(a, "-") || a == "-" {
			return i
		}
		if spec.noArg[a] || strings.Contains(a, "=") {
			i++
			continue
		}
		if spec.withArg[a] {
			i += 2
			continue
		}
		i++
	}
	return -1
}

// ---------------------------------------------------------------------------
// Global-flag tables for git, kubectl, terraform, doctl (Safe Subset (i))
// ---------------------------------------------------------------------------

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
