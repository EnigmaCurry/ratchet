package bashgate

import (
	"github.com/EnigmaCurry/ratchet/internal/bashgate/cardtext"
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

// shellKeywords are never taken for a program, quoted or not. bash keeps the
// body of $(...) as text that it prints from what it has parsed, with the
// redirections last, and reads that text again when it runs. So in
// `$(<f ! rm x)` the `!` is a program for the parser and the keyword in the end.
var shellKeywords = map[string]bool{
	"!": true, "time": true, "[[": true, "]]": true, "{": true, "}": true, "if": true, "then": true, "else": true, "elif": true, "fi": true,
	"case": true, "esac": true, "for": true, "select": true, "while": true, "until": true, "do": true, "done": true, "in": true, "function": true, "coproc": true,
}

func isFixedWord(w parsedWord) bool { return !w.dynamic && !w.hasUnquotedGlob }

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
	for _, k := range strings.Fields(whitelistedInterpreters) {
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
		p.failOpaque(say("uses a variable or substitution in the command name"))
		return
	}
	if strings.TrimSpace(w0.text) == "" {
		p.failOpaque(say("has an empty command name"))
		return
	}
	if w0.hasUnquotedGlob || (w0.text != "[" && strings.ContainsAny(w0.text, "*?[]")) {
		p.failOpaque(say("uses a wildcard pattern in the command name"))
		return
	}

	prog := filepath.Base(w0.text)
	hasSlash := strings.Contains(w0.text, "/")

	if shellKeywords[prog] {
		p.failOpaque(say("uses the shell keyword %s in the place of a program, which bash can read in two ways", progText(prog)))
		return
	}

	// 0. A command under another name, or one that starts a program.
	if name, option := usualName(prog); name != prog {
		usual := []parsedWord{staticWord(strings.TrimSuffix(w0.text, prog) + name)}
		if option != "" {
			usual = append(usual, staticWord(option))
		}
		usual = append(usual, words[1:]...)
		p.inspectAs(words, usual, hasPipeOrStdin, hasDynamicHdoc)
		return
	}
	if reason := startsProgram(prog, words); reason != none {
		p.failOpaque(reason)
		return
	}

	if prog == "sqlite3" && hasPipeOrStdin && sqliteReadsStdin(words) {
		p.failOpaque(say("feeds commands to sqlite3 on standard input, where a line that starts with a dot can run a shell command; write the SQL as an argument"))
		return
	}

	// 1. Disallowed bash builtins (every builtin from compgen -b minus the 12 allowed).
	if opaqueBashBuiltins[prog] {
		p.failOpaque(say("uses the shell builtin %s, which this mode does not read", progText(prog)))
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
		if p.paths().sshReadsOld {
			p.failOpaque(say(setsReadVariable, word("OLDPWD")))
			return
		}
		p.noteCd(words)
	case "exit", "return":
		if reason := checkExitReturnBuiltin(prog, words); reason != none {
			p.failOpaque(reason)
			return
		}
	case "test", "[":
		if reason := checkTestBuiltin(prog, words); reason != none {
			p.failOpaque(reason)
			return
		}
	case "printf":
		if reason := checkPrintfBuiltin(words); reason != none {
			p.failOpaque(reason)
			return
		}
	case "export":
		// Plain `export NAME=word` is parsed as *syntax.DeclClause; reaching
		// CallExpr means `export` was quoted/escaped/path-prefixed (e.g.
		// `"export" FOO=$X`), which disables bash's declaration-builtin rules
		// and enables word-splitting into arbitrary variable assignments.
		p.failOpaque(say("quoted or escaped export is not allowed without approval"))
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
	// with no flags before FILE and no piped/redirected stdin. The reasons use the
	// plain name: whatever follows a version is the command's own text.
	if name := interpreterName(prog); name != "" {
		if hasPipeOrStdin {
			p.failOpaque(say("pipes or redirects standard input into %s", progText(name)))
			return
		}
		if len(words) < 2 {
			p.failOpaque(say("interactive or standard-input %s invocation", progText(name)))
			return
		}
		if words[1].dynamic {
			p.failOpaque(say("%s uses a dynamic option or script path", progText(name)))
			return
		}
		if words[1].text == "" || strings.HasPrefix(words[1].text, "-") {
			p.failOpaque(say("%s option %s is not allowed without approval", progText(name), word(words[1].text)))
			return
		}
		if subcommandInterpreters[name] && !strings.ContainsAny(words[1].text, "./") {
			p.failOpaque(say("%s could read %s as one of its own commands, some of which run code from the command line; for a script write ./ in front", progText(name), word(words[1].text)))
			return
		}
		p.recordExecutedCommand(words, hasSlash, true)
		p.emitCommand(words, hasDynamicHdoc)
		return
	}

	// 6. `sed` / `gsed` static-only positive whitelist (Safe Subset (h)).
	if prog == "sed" || prog == "gsed" {
		if reason := checkSedWhitelist(prog, words); reason != none {
			p.failOpaque(reason)
			return
		}
		p.recordExecutedCommand(words, hasSlash, false)
		p.emitCommand(words, hasDynamicHdoc)
		return
	}

	// 7. `find` static-only read-only predicate whitelist (Safe Subset (g), (h)).
	if prog == "find" {
		if reason := checkFindWhitelist(words); reason != none {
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
			p.failOpaque(say("feeds commands to sftp on standard input, where a line that starts with '!' runs a local command"))
			return
		}
		reason, globReason := checkOptionAllowList(prog, words[1:], spec)
		if reason != none {
			p.failOpaque(reason)
			return
		}
		p.noteLeadingGlob(globReason)
	}

	if strings.HasPrefix(prog, "git-") || prog == "scalar" {
		advice := none
		if sub := strings.TrimPrefix(prog, "git-"); gitSubcommandAllowLists[sub].bare != nil {
			advice = say("; write it as `%s`", progText("git "+sub))
		}
		p.failOpaque(say("%s is a git program that has no list of known options%s", progText(prog), advice))
		return
	}

	// 9. Static-only pre-subcommand global-flag table for git/kubectl/terraform/doctl (Safe Subset (i)),
	// plus per-subcommand positive option allow-lists for git (Ruling B).
	if _, hasGlobalTable := cliGlobalFlagTables[prog]; hasGlobalTable {
		if _, reason := normalizeCLIGlobalFlags(prog, words); reason != none {
			p.failOpaque(reason)
			return
		}
		if prog == "git" {
			reason, globReason := checkGitPostSubcommand(words)
			if reason != none {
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
	sc.Typed = p.typed
	sc.shape = p.shape
	sc.writes = asksAlone(sc.Program, words)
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

func checkExitReturnBuiltin(prog string, words []parsedWord) cardtext.Text {
	if len(words) == 1 {
		return none
	}
	if len(words) != 2 || words[1].dynamic || !isPlainUnsignedDecimal(words[1].text) {
		return say("%s requires no operand or a single static exit code", progText(prog))
	}
	return none
}

// checkPrintfBuiltin enforces Safe Subset (f): printf's FIRST argument MUST be
// a static literal not starting with '-' (closing -v and dynamic option bypasses).
func checkPrintfBuiltin(words []parsedWord) cardtext.Text {
	if len(words) < 2 {
		return say("printf is missing a format string")
	}
	if words[1].dynamic {
		return say("printf uses a dynamic format or option argument")
	}
	if strings.HasPrefix(words[1].text, "-") {
		return say("printf option %s is not allowed without approval", word(words[1].text))
	}
	return none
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

func checkTestBuiltin(prog string, words []parsedWord) cardtext.Text {
	args := words[1:]
	if prog == "[" {
		if len(args) == 0 || args[len(args)-1].dynamic || args[len(args)-1].text != "]" {
			return say("[ is missing a static closing ']'")
		}
		args = args[:len(args)-1]
	}
	if len(args) == 0 {
		return none
	}
	// Reject unquoted dynamic expansions, $@, and unquoted globs in test/[
	// because word splitting or globbing can inject operators (e.g. -v) at runtime.
	for _, w := range args {
		if w.unquoted || w.hasMultiWordParam {
			return say("%s uses an unquoted expansion or $@ that may split into operators", progText(prog))
		}
		if w.hasUnquotedGlob {
			return say("%s uses an unquoted wildcard that may expand into operators", progText(prog))
		}
	}
	tp := &testParser{args: args}
	if !tp.parseOr() || tp.pos != len(tp.args) {
		if tp.reason != none {
			return tp.reason
		}
		return say("%s uses an unsupported or dynamic test operator", progText(prog))
	}
	return none
}

type testParser struct {
	args   []parsedWord
	pos    int
	reason cardtext.Text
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
			tp.reason = say("test numeric operator %s is not allowed without approval", word(op.text))
			return false
		}
		// Reject a dynamic token in binary-operator position (when not followed by -a/-o/`)`).
		if op.dynamic {
			tp.reason = say("test uses a dynamic operator")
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
			tp.reason = say("test uses a dynamic operator")
			return false
		}
		if allowedTestUnaryOps[op.text] {
			tp.pos += 2
			return true
		}
		if op.text == "-v" || op.text == "-R" {
			tp.reason = say("test %s evaluates variable subscripts as shell arithmetic", word(op.text))
			return false
		}
		if strings.HasPrefix(op.text, "-") && !tp.isStatic(tp.pos+1, "-a") && !tp.isStatic(tp.pos+1, "-o") && !tp.isStatic(tp.pos+1, ")") {
			tp.reason = say("test operator %s is not allowed without approval", word(op.text))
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

func checkSedWhitelist(prog string, words []parsedWord) cardtext.Text {
	// Safe Subset (h): EVERY argument of sed must be a static literal (no dynamic words or unquoted globs).
	for _, w := range words[1:] {
		if w.dynamic || w.hasUnquotedGlob {
			return say("%s with a variable or an unquoted wildcard is not inspected; write the file names out", progText(prog))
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
			return say("%s option %s is not allowed without approval", progText(prog), word(a))
		}
		if a == "-e" {
			if i+1 >= len(words) {
				return say("%s -e requires a static script expression", progText(prog))
			}
			scripts = append(scripts, words[i+1].text)
			i += 2
			continue
		}
		i++
	}
	if len(scripts) == 0 {
		if i >= len(words) {
			return say("%s is missing a script expression", progText(prog))
		}
		scripts = append(scripts, words[i].text)
		i++
	}
	for k := i; k < len(words); k++ {
		if strings.HasPrefix(words[k].text, "-") && words[k].text != "-" {
			return say("unexpected option %s after %s script", word(words[k].text), progText(prog))
		}
	}
	for _, sc := range scripts {
		if !isSafeWhitelistedSedScript(sc) {
			return say("%s script is outside the safe whitelist", progText(prog))
		}
	}
	return none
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

func checkFindWhitelist(words []parsedWord) cardtext.Text {
	// Safe Subset (h): EVERY argument of find must be a static literal (no dynamic words or unquoted globs).
	for _, w := range words[1:] {
		if w.dynamic || w.hasUnquotedGlob {
			return say("find with a variable or an unquoted wildcard is not inspected; write the values out and put quotes around wildcards")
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
			return say("find %s executes another command and is not inspected", word(a))
		case "-fprint", "-fprint0", "-fprintf", "-fls":
			return say("find %s writes directly to files", word(a))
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
			return say("%s is not on the gate's list for find", word(a))
		}
	}
	return none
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
func normalizeCLIGlobalFlags(prog string, words []parsedWord) ([][]parsedWord, cardtext.Text) {
	spec, ok := cliGlobalFlagTables[prog]
	if !ok || len(words) < 2 {
		return nil, none
	}
	i := 1
	for i < len(words) {
		w := words[i]
		if w.dynamic || w.hasUnquotedGlob {
			return nil, say("%s uses a variable or wildcard before the subcommand; write that part out", progText(prog))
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
			return nil, say("%s is not on the gate's list for %s before the command", word(a[:eq]), progText(prog))
		}
		if spec.longReqArg[a] {
			if i+1 >= len(words) {
				return nil, say("%s global option %s is missing its argument", progText(prog), word(a))
			}
			val := words[i+1]
			if val.dynamic || val.hasUnquotedGlob {
				return nil, say("%s global option %s uses a variable or wildcard; write its value out", progText(prog), word(a))
			}
			if strings.HasPrefix(val.text, "-") {
				return nil, say("%s global option %s is followed by another option", progText(prog), word(a))
			}
			i += 2
			continue
		}
		return nil, say("%s is not on the gate's list for %s before the command", word(a), progText(prog))
	}
	if i > 1 && i < len(words) {
		stripped := make([]parsedWord, 0, 1+len(words)-i)
		stripped = append(stripped, staticWord(prog))
		stripped = append(stripped, words[i:]...)
		return [][]parsedWord{stripped}, none
	}
	return nil, none
}
