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
	// More programs that only start another one. Their own options are not read,
	// so every use asks.
	"setpriv":           "runs another command through setpriv",
	"runcon":            "runs another command through runcon",
	"capsh":             "runs another command through capsh",
	"sg":                "runs another command through sg",
	"gosu":              "runs another command through gosu",
	"su-exec":           "runs another command through su-exec",
	"pkexec":            "runs another command through pkexec",
	"run0":              "runs another command through run0",
	"systemd-run":       "runs another command through systemd-run",
	"start-stop-daemon": "runs another command through start-stop-daemon",
	"choom":             "runs another command through choom",
	"uclampset":         "runs another command through uclampset",
	"coresched":         "runs another command through coresched",
	"numactl":           "runs another command through numactl",
	"pipesz":            "runs another command through pipesz",
	"ssh-agent":         "can run another command (ssh-agent COMMAND)",
	"tini":              "runs another command through tini",
	"tini-static":       "runs another command through tini-static",
	"dumb-init":         "runs another command through dumb-init",
	"catatonit":         "runs another command through catatonit",
	"fakeroot":          "runs another command through fakeroot",
	"fakechroot":        "runs another command through fakechroot",
	"proot":             "runs another command through proot",
	"dbus-run-session":  "runs another command through dbus-run-session",
	"dbus-launch":       "runs another command through dbus-launch",
	"bwrap":             "runs another command through bwrap",
	"coreutils":         "runs multi-call applets through coreutils",
	// Other names of setarch
	"uname26": "runs another command through uname26",
	"i386":    "runs another command through i386",
	"i486":    "runs another command through i486",
	"i586":    "runs another command through i586",
	"i686":    "runs another command through i686",
	"x86_64":  "runs another command through x86_64",
	"aarch64": "runs another command through aarch64",
	"arm64":   "runs another command through arm64",
	"armv7l":  "runs another command through armv7l",
	"armv8l":  "runs another command through armv8l",
	// Little languages & runtimes
	"awk":  "awk programs are not inspected",
	"gawk": "awk programs are not inspected",
	"mawk": "awk programs are not inspected",
	"nawk": "awk programs are not inspected",
	"deno": "deno subcommands are not inspected",
}

// shellKeywords are never taken for a program, quoted or not. bash keeps the
// body of $(...) as text that it prints from what it has parsed, with the
// redirections last, and reads that text again when it runs. So in
// `$(<f ! rm x)` the `!` is a program for the parser and the keyword in the end.
var shellKeywords = map[string]bool{
	"!": true, "time": true, "[[": true, "]]": true, "{": true, "}": true, "if": true, "then": true, "else": true, "elif": true, "fi": true,
	"case": true, "esac": true, "for": true, "select": true, "while": true, "until": true, "do": true, "done": true, "in": true, "function": true, "coproc": true,
}

// programAliases are other names of programs that the gate treats specially.
// Such a command is read as if it had the usual name.
var programAliases = map[string]string{
	"hub": "git", "slogin": "ssh", "wget2": "wget", "rsync-ssl": "rsync",
	// GNU programs under the names they have next to others
	"gcp": "cp", "gmv": "mv", "gln": "ln", "grm": "rm", "ginstall": "install", "gtee": "tee", "gdd": "dd", "gtruncate": "truncate", "gpatch": "patch", "gtar": "tar", "glink": "link",
	"gsort": "sort", "gshuf": "shuf", "gsplit": "split", "gcsplit": "csplit", "guniq": "uniq", "gfind": "find", "gtouch": "touch", "gchmod": "chmod",
	"genv": "env", "gnice": "nice", "gnohup": "nohup", "gtimeout": "timeout", "gstdbuf": "stdbuf", "gchroot": "chroot", "gxargs": "xargs", "gtime": "time",
}

// programStarter is a program of which some forms start another one.
type programStarter struct {
	plain [][]string // words in front of the command, when they are all there is: `uv run CMD`
	subs  string     // the subcommands that start something; "" when the program does nothing else
}

var programStarters = map[string]programStarter{
	"npx":    {plain: [][]string{{}}},
	"uvx":    {plain: [][]string{{}}},
	"bunx":   {plain: [][]string{{}}},
	"uv":     {plain: [][]string{{"run"}, {"tool", "run"}}, subs: "run"},
	"mise":   {plain: [][]string{{"exec", "--"}, {"x", "--"}}, subs: "exec x"},
	"npm":    {subs: "exec exe x explore"}, // reads options behind the command too
	"direnv": {subs: "exec"},
}

func isFixedWord(w parsedWord) bool { return !w.dynamic && !w.hasUnquotedGlob }

// startedCommand returns the command that words start through a programStarter.
// It is found only when no option stands in front of it; nobody reads those, so
// they ask. Both results are empty when nothing is started.
func startedCommand(prog string, words []parsedWord) (inner []parsedWord, reason string) {
	st, ok := programStarters[prog]
	if !ok {
		return nil, ""
	}
	args := words[1:]
	for _, front := range st.plain {
		if len(args) <= len(front) {
			continue
		}
		same := true
		for i, f := range front {
			same = same && isFixedWord(args[i]) && args[i].text == f
		}
		if next := args[len(front)]; same && isFixedWord(next) && !strings.HasPrefix(next.text, "-") {
			return args[len(front):], ""
		}
	}
	reason = fmt.Sprintf("can start another program through %s in a form that is not read; write the program directly behind `%s`", prog, strings.TrimSpace(prog+" "+strings.Join(firstOf(st.plain), " ")))
	if len(st.plain) == 0 {
		reason = "can start another program through " + prog
	}
	if st.subs == "" {
		if len(args) == 1 && isFixedWord(args[0]) && (args[0].text == "--version" || args[0].text == "--help") {
			return nil, ""
		}
		return nil, reason
	}
	starts := func(w parsedWord) bool {
		return !isFixedWord(w) || strings.Contains(" "+st.subs+" ", " "+w.text+" ")
	}
	if prog == "uv" && len(args) > 0 && args[0].text == "tool" {
		args = args[1:]
	}
	for i, w := range args {
		if starts(w) {
			return nil, reason
		}
		if i == 0 && !strings.HasPrefix(w.text, "-") {
			break // the subcommand is another one
		}
	}
	return nil, ""
}

func firstOf(s [][]string) []string {
	if len(s) == 0 {
		return nil
	}
	return s[0]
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

// subcommandInterpreters have commands of their own in the place of the script
// (`node inspect -e CODE`, `bun exec CODE`), so a script needs a path or extension.
var subcommandInterpreters = map[string]bool{"node": true, "nodejs": true, "bun": true}

func isWhitelistedInterpreter(prog string) bool {
	if whitelistedInterpreters[prog] {
		return true
	}
	return strings.HasPrefix(prog, "python3.") || strings.HasPrefix(prog, "python2.") || strings.HasPrefix(prog, "lua5")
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

	if shellKeywords[prog] {
		p.failOpaque(fmt.Sprintf("uses the shell keyword %q in the place of a program, which bash can read in two ways", prog))
		return
	}

	// 0. A command under another name, or behind a program that starts it.
	if name, ok := programAliases[prog]; ok {
		usual := append([]parsedWord{staticWord(strings.TrimSuffix(w0.text, prog) + name)}, words[1:]...)
		p.inspectAs(words, usual, hasPipeOrStdin, hasDynamicHdoc)
		return
	}
	if inner, reason := startedCommand(prog, words); reason != "" {
		p.failOpaque(reason)
		return
	} else if inner != nil {
		if _, again := programStarters[programName(inner)]; again {
			p.failOpaque("starts a program that starts another program")
			return
		}
		p.inspectAs(words, inner, hasPipeOrStdin, hasDynamicHdoc)
		if hasSlash && !p.hasPathOrInterpRun {
			p.hasPathOrInterpRun, p.pathOrInterpName = true, w0.text
		}
		return
	}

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
		p.noteCd(words)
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
		if subcommandInterpreters[prog] && !strings.ContainsAny(words[1].text, "./") {
			p.failOpaque(fmt.Sprintf("%s could read %q as one of its own commands, some of which run code from the command line; for a script write ./ in front", prog, words[1].text))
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
		if prog == "sftp" && hasPipeOrStdin {
			p.failOpaque("feeds commands to sftp on standard input, where a line that starts with '!' runs a local command")
			return
		}
		reason, globReason := checkOptionAllowList(prog, words[1:], spec)
		if reason != "" {
			p.failOpaque(reason)
			return
		}
		p.noteLeadingGlob(globReason)
	}

	if strings.HasPrefix(prog, "git-") || prog == "scalar" {
		advice := ""
		if sub := strings.TrimPrefix(prog, "git-"); gitSubcommandAllowLists[sub].bare != nil {
			advice = "; write it as `git " + sub + "`"
		}
		p.failOpaque(prog + " is a git program that has no list of known options" + advice)
		return
	}

	// 9. Static-only pre-subcommand global-flag table for git/kubectl/terraform/doctl (Safe Subset (i)),
	// plus per-subcommand positive option allow-lists for git (Ruling B).
	if _, hasGlobalTable := cliGlobalFlagTables[prog]; hasGlobalTable {
		if _, reason := normalizeCLIGlobalFlags(prog, words); reason != "" {
			p.failOpaque(reason)
			return
		}
		if prog == "git" {
			reason, globReason := checkGitPostSubcommand(words)
			if reason != "" {
				p.failOpaque(reason)
				return
			}
			p.noteLeadingGlob(globReason)
		}
	}

	p.recordExecutedCommand(words, hasSlash, false)
	p.emitCommand(words, hasDynamicHdoc)
}

// inspectAs reads words as what they come down to. Allow rules see the command
// as it is written, ask rules see both.
func (p *astExtractor) inspectAs(words, real []parsedWord, hasPipeOrStdin, hasDynamicHdoc bool) {
	at := len(p.commands)
	p.inspectCommand(real, hasPipeOrStdin, hasDynamicHdoc)
	if p.opaque || len(p.commands) != at+1 {
		return
	}
	inner := p.commands[at]
	p.commands = p.commands[:at]
	p.emitCommand(words, hasDynamicHdoc)
	p.commands[at].real, p.commands[at].writes = &inner, inner.writes
}

func (p *astExtractor) recordExecutedCommand(words []parsedWord, hasSlash, isInterpWithFile bool) {
	prog := programName(words)
	p.noteProgram(prog, words)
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
	sc := buildSimpleCommand(words, hasDynamicHdoc, p.redirWords, p.paths().home)
	sc.shape = p.shape
	sc.writes = writesFiles(sc.Program, words)
	p.commands = append(p.commands, sc)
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
			return fmt.Sprintf("%s with a variable or an unquoted wildcard is not inspected; write the file names out", prog)
		}
	}
	var scripts []string
	i := 1
	for i < len(words) {
		a := words[i].text
		if !strings.HasPrefix(a, "-") || a == "-" {
			break
		}
		if _, ok := sedSafeOptions[a]; !ok {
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
			return "find with a variable or an unquoted wildcard is not inspected; write the values out and put quotes around wildcards"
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
		if _, ok := findReadOnlyArgFlags[a]; ok {
			expectVal = true
			continue
		}
		if _, ok := findReadOnlyNoArgFlags[a]; ok {
			continue
		}
		if strings.HasPrefix(a, "-O") && len(a) == 3 && a[2] >= '0' && a[2] <= '3' {
			continue
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			return fmt.Sprintf("%s is not on the gate's list for find", a)
		}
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
		if spec.longReqArg[a] {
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
			return nil, fmt.Sprintf("%s uses a variable or wildcard before the subcommand; write that part out", prog)
		}
		a := w.text
		if !strings.HasPrefix(a, "-") || a == "-" {
			break
		}
		if spec.longNoArg[a] {
			i++
			continue
		}
		if eq := strings.IndexByte(a, '='); eq > 0 {
			if flag := a[:eq]; spec.longReqArg[flag] || spec.longOptArg[flag] {
				i++
				continue
			}
			return nil, fmt.Sprintf("%s is not on the gate's list for %s before the command", a[:eq], prog)
		}
		if spec.longReqArg[a] {
			if i+1 >= len(words) {
				return nil, fmt.Sprintf("%s global option %q is missing its argument", prog, a)
			}
			val := words[i+1]
			if val.dynamic || val.hasUnquotedGlob {
				return nil, fmt.Sprintf("%s global option %q uses a variable or wildcard; write its value out", prog, a)
			}
			if strings.HasPrefix(val.text, "-") {
				return nil, fmt.Sprintf("%s global option %q is followed by another option", prog, a)
			}
			i += 2
			continue
		}
		return nil, fmt.Sprintf("%s is not on the gate's list for %s before the command", a, prog)
	}
	if i > 1 && i < len(words) {
		stripped := make([]parsedWord, 0, 1+len(words)-i)
		stripped = append(stripped, staticWord(prog))
		stripped = append(stripped, words[i:]...)
		return [][]parsedWord{stripped}, ""
	}
	return nil, ""
}
