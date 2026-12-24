package bashgate

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The other fuzzers share the gate's parser, so they cannot notice when bash
// reads a script differently. The tests here run scripts in the installed bash.
// Every program a script can reach is a stub that writes down its arguments:
// PATH holds only those stubs, scripts are put together from a fixed list of
// pieces without any path, and HOME and the working directory are scratch.

var differentialStubs = []string{"evil", "ok", "cat", "cmd", "git"}

const argSep = "\x1f"

// diffWorker owns one scratch directory, so that workers can run side by side.
type diffWorker struct {
	bin, home, log string
	runs           int
	refused        bool // bash called the script a syntax error
}

func newDiffWorker(t testing.TB) *diffWorker {
	t.Helper()
	root := t.TempDir()
	w := &diffWorker{bin: filepath.Join(root, "bin"), home: filepath.Join(root, "home")}
	if err := os.Mkdir(w.bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// One write per command, so that lines of commands running at the same time
	// stay apart. bash writes up to each newline, so newlines travel as \x1e.
	stub := "#!/bin/bash\nr=${0##*/}; for a in \"$@\"; do r+=$'\\037'$a; done; printf '%s\\0' \"${r//$'\\n'/$'\\036'}\" >>\"$RATCHET_LOG\"\n"
	for _, s := range differentialStubs {
		if err := os.WriteFile(filepath.Join(w.bin, s), []byte(stub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return w
}

// run returns what bash executed, one string per command (arguments joined by
// argSep), and whether bash finished by itself.
func (w *diffWorker) run(script string) ([]string, bool) {
	// A log for each run: a background job of the last one can still be writing.
	os.Remove(w.log)
	w.runs++
	w.log = fmt.Sprintf("%s.log%d", w.bin, w.runs)
	os.RemoveAll(w.home)
	os.Mkdir(w.home, 0o755)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// The same form the sandbox uses to run a command. `timeout` and the limit end
	// an endless loop when the fuzzer stops this process in the middle of a script.
	args := []string{"/bin/bash", "-c", `ulimit -t 2 -v 2000000; eval "$RATCHET_CMD"`}
	if limit, err := exec.LookPath("timeout"); err == nil {
		args = append([]string{limit, "-s", "KILL", "10"}, args...)
	}
	c := exec.CommandContext(ctx, args[0], args[1:]...)
	c.Dir = w.home
	c.Env = []string{"PATH=" + w.bin, "HOME=" + w.home, "TMPDIR=" + w.home, "LC_ALL=C.UTF-8", "RATCHET_LOG=" + w.log, "RATCHET_CMD=" + script}
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	c.Cancel = func() error { return syscall.Kill(-c.Process.Pid, syscall.SIGKILL) }
	c.WaitDelay = time.Second
	msg, _ := c.CombinedOutput() // also waits for background jobs, which hold the pipe
	w.refused = strings.Contains(string(msg), "syntax error")
	b, _ := os.ReadFile(w.log)
	out := strings.ReplaceAll(strings.TrimSuffix(string(b), "\x00"), "\x1e", "\n")
	if out == "" {
		return nil, ctx.Err() == nil
	}
	return strings.Split(out, "\x00"), ctx.Err() == nil
}

// gateCovers reports whether c is a reading of the executed command.
func (w *diffWorker) gateCovers(c SimpleCommand, executed string) bool {
	if c.real != nil && w.gateCovers(*c.real, executed) {
		return true // a stub of `uv` runs its arguments
	}
	if !c.HasDynamicArgs {
		argv := append([]string(nil), c.Argv...)
		for i, a := range argv {
			if i < len(c.Tilde) && c.Tilde[i] {
				argv[i] = w.home + a[1:]
			}
		}
		return strings.Join(argv, argSep) == executed
	}
	spaced := strings.ReplaceAll(strings.ReplaceAll(executed, w.home, "~"), argSep, " ")
	for _, tm := range c.Templates {
		if GlobIntersectsTemplate(EscapeGlobLiteral(spaced), tm) {
			return true
		}
	}
	return false
}

// compare runs a script the gate can read and returns a description of any
// difference: a command bash ran that the gate did not see, or, in a script
// without branches, one the gate saw that bash did not run.
func (w *diffWorker) compare(script string, parsed ParsedCommand) string {
	if tooManyWords(script) {
		return ""
	}
	executed, finished := w.run(script)
	for _, x := range executed {
		covered := false
		for _, c := range parsed.Commands {
			covered = covered || w.gateCovers(c, x)
		}
		if !covered {
			return fmt.Sprintf("%q: gate read %+v; bash ran %q", script, commandTexts(parsed), strings.Split(x, argSep))
		}
	}
	if !finished || w.refused || !straightLine(script) || strings.HasPrefix(script, "-") { // `eval -x` is a usage error
		return ""
	}
	for _, c := range parsed.Commands {
		if len(c.Argv) == 0 || !isDifferentialStub(c.Argv[0]) {
			continue
		}
		ran := false
		for _, x := range executed {
			ran = ran || w.gateCovers(c, x)
		}
		if !ran {
			return fmt.Sprintf("%q: gate read %q, which bash did not run (it ran %q)", script, c.Argv, executed)
		}
	}
	return ""
}

func commandTexts(p ParsedCommand) []string {
	var out []string
	for _, c := range p.Commands {
		out = append(out, c.Raw)
	}
	return out
}

func isDifferentialStub(name string) bool {
	for _, s := range differentialStubs {
		if s == name {
			return true
		}
	}
	return false
}

// straightLine is true for scripts in which every command has to run: nothing
// that branches, loops, leaves early, redirects (which can fail) or changes
// directory. It may say false too often.
func straightLine(s string) bool {
	for _, w := range []string{"&", "||", "if", "while", "until", "for", "case", "exit", "return", "<", ">", "cd", "$", "`", "export", "=", "set"} {
		if strings.Contains(s, w) {
			return false
		}
	}
	return true
}

// differentialBases really run `evil`; the sweep and the fuzzer bend them.
var differentialBases = []string{
	"echo \"$(evil x)\"", "echo $(evil x)", "echo \"`evil x`\"", "echo `evil x`", "ok; evil x", "ok && evil x", "ok | evil x", "ok & evil x",
	"cat <<E\nb\nE\nevil x", "cat <<E\n$(evil x)\nE", "cat <<E\n`evil x`\nE", "cat <<'E'\nb\nE\nevil x", "cat <<\"E\"\nb\nE\nevil x", "cat <<-E\n\tb\n\tE\nevil x",
	"cat <<\\E\nb\nE\nevil x", "cat <<E; evil x\nb\nE", "cat <<A <<B\na\nA\nb\nB\nevil x", "cat <<< \"a$(evil x)\"", "cat <<E | evil x\nb\nE",
	"cat <<'E'\na \\\n -b\nE\nevil x", "ok \\\n  a \\\n  b\nevil x", "ok a \\\n  b; evil x", "ok 'a \\\nb'\nevil x", "ok \"a \\\nb\"\nevil x",
	"ok a \\\n  b <<E\nc\nE\nevil x", "ok <<E a \\\n  b\nc\nE\nevil x", "ok a && \\\n  evil x", "ok a | \\\n  evil x", "ok a # c \\\nevil x",
	"if ok; then evil x; fi", "for i in a; do evil x; done", "case a in a) evil x;; esac", "{ evil x; }", "( evil x )", "! evil x", "A=1 evil x", "A=$(evil x)",
	"export A=$(evil x)", ">f evil x", "2>&1 evil x", "evil x >f", "ok # c\nevil x", "ok \\\\\nevil x", "ok 'a\nb'\nevil x", "ok \"a\\\"\" ; evil x", "ok 'a\\' ; evil x",
	"echo \"$(echo \"$(evil x)\")\"", "while evil x; do exit; done", "echo \"$(cat <<E\n)\nE\nevil x)\"", "echo \"$(cat <<'E'\n)\nE\n)\"; evil x", "echo `echo \\`evil x\\``",
	"git commit -m \"$(cat <<'EOF'\nfix: it's a \"test\"\n\nbody $(evil y)\nEOF\n)\"; evil x",
	"echo \"$(cat <<E\nb\nE\nevil a ; ok c)\"", "echo $(cat <<'E'\nb\nE\nevil a; ok c)", "echo \"$(ok \"$(cat <<E\nb\nE\n)\"; evil x)\"", "echo \"$(cat <<'E')\nb\nE\n)\"; evil x", "cat <<E\n$(ok <<F\na\nF\n)\nE\nevil x",
	"echo $(cat <<'E'\nb\nE evil x; evil c)", "echo \"$(cat <<E\nb\nEF evil c)\"\nE\n)\"", "echo $(cat <<-E\n\tb\n\tE evil c)",
	"ok a \\\n  && evil x", "ok a \\\n| evil x", "ok 'a b' \\\n  || ok b \\\n && evil x", "ok a >f \\\n && evil x", "( ok a ) \\\n && evil x", "ok a \\\n && \\\n evil x", "! ok a \\\n || evil x", "ok a; \\\n  evil x", "ok a && \\\nevil x | \\\n ok b; \\\nevil y", "ok a || \\\nok b && \\\n \\\n evil x # c", "( ok a; \\\n evil x )", "{ ok a && \\\n evil x; }", "ok a; \\\n#b\nevil x", "if ok; then ok a; \\\n evil x; fi",
	"echo `echo 'a`; evil x #'`", "A=`echo 'a`; evil x #'`", "echo \"`echo 'a\"{\\',b}' ; evil x #'`\"", "ok 'a`b' ; evil x", "ok \"a\\`b\\`\"; evil x", "echo \"$(ok 'a`b')\"; evil x", "cat <<'E'\n`a`\nE\nevil x", "ok # `\nevil x", "ok {'`',\"\\`\"} ; evil x",
	"evil ~/x 'a\nb'\\", "ok # c\nevil a\\\\\\",
	"evil 'a b' \"c d\" e\\ f", "evil -f --x=y a", "evil \"$A\" b", "evil a*b ./c", "evil ~/x '~/x'", "evil {a,b}", "evil D=~/x 'D=~/x' D=a:~", "evil D=a\\\":~ D=\"a\":~/x D[1]=~ D+=~", "evil a=~ --x=~/y", "evil '' \"\"", "evil \u00e9 '\u00a0'",
}

var differentialInserts = []string{
	"\\\n", "\\\n", "\\\n", " \\\n", " \\\n ", "\\\r\n", "\r", "\r\n", "\\", "\\\\", "\n", "'", "\"", "`", "$", "#", " #", " ", "\t", "{", "}", "(", ")", "''", "\"\"",
	"\\\n\\\n", "!", "-", "<", "<<E\n", "<<'E'\n", "<<-E\n", "\nE\n", "\n\tE\n", "E", "&", ";", "=", "\u00a0", "\u0085", "\u2028", "\v", "\f", "\x01", "\u200b", "$(", "${", "\\$", "\\\"", "\\'", "\nE evil z)", "\nEF; evil z)\nE\n",
	" \\\n && ", " \\\n| ", " \\\n  || ", " \\\n \\\n| ", " \\\n&&", " \\\n;", " \\\n& ", "\\\n&& ", " && \\\n", " || \\\n", " | \\\n", "; \\\n", "; \\\n \\\n ", " |\\\n", " & \\\n", ";; \\\n",
}

var differentialPieces = []string{
	"evil", "evil x", "ok", "ok a", "cat", "cmd ", " ", " ", " ", "\n", "\n", ";", "&&", "||", "|", "&", "|&", "(", ")", "{ ", "; }", "'", "'", "\"", "\"", "`", "\\", "\\\n", " \\\n ", "\\\\", "$", "$(", ")", "${", "}", "#", " #",
	"<<E\n", "<<'E'\n", "<<-E\n", "<<\"E\"\n", "<<E\\\nF\n", "\nE\n", "\n\tE\n", "E", "EF", "<<<", "<", ">", ">f", "2>&1", "&>f", "!", "if ", "then ", "fi", "else ", "elif ", "while ", "do ", "done", "for i in a b", "case a in a)", ";;", "esac", "a|b)",
	"=", "A=", "A=1 ", "[", "]", "*", "?", "~", "{a,b}", "\t", "\v", "\u00a0", "\u2028", "\u0085", "\u00e9", "\xff", "$A", "\"$A\"", "$1", "$@", "$'", "$\"", "true", "false", "echo ", "echo evil", "test ", "in ", "function ", "time ", "export ", "export A=1",
	"\\'", "\\\"", "\\`", "\\$", "-", "--", "!(", "@(", "+(", "$((", "))", "((", "$[", "<(", "0", "1", "10>&1", "&-", "<&", "{x}", "{", "}", "cd ", "exit", "printf %s ", ":", "\r", "\r\n", "\\\r\n",
}

// differentialFrames hold a run of differentialFillers. They aim at the places
// where bash reads text inside a substitution or a quote by other rules than
// outside: nested quotes, backquotes, comments, braces next to quotes, `case`
// patterns, here-documents and the double-bracket forms.
var differentialFrames = [][2]string{
	{"echo \"`ok ", "`\""}, {"echo `ok ", "`"}, {"A=`ok ", "`; ok"}, {"cat <<E\n`ok ", "`\nE\nevil z"}, {"echo $(ok `ok ", "`)"},
	{"echo \"$(ok ", ")\""}, {"echo $(ok ", ")"}, {"A=$(ok ", "); evil z"}, {"echo \"$(ok \"$(ok ", ")\")\"; evil z"}, {"echo $(ok $(ok ", ")); evil z"},
	{"ok ", "; evil z"}, {"ok \"", "\" ; evil z"}, {"ok '", "' ; evil z"}, {"ok {a,", "} ; evil z"}, {"ok x{\"$(ok ", ")\",b}"}, {"ok x{$(ok ", "),b}; evil z"},
	{"cat <<E ", "\n$(evil q)\nE"}, {"cat <<E\n", "\nE\nevil z"}, {"cat <<'E'\n", "\nE\nevil z"}, {"echo \"$(cat <<'E'\n", "\nE\n)\"; evil z"}, {"echo \"$(cat <<E\n", "\nE\n)\"; evil z"},
	{"echo $(case a in a) ", ";; esac); evil z"}, {"echo $(case a in (a) ok ;; b) ", ";; esac); evil z"}, {"echo \"$(case ')' in \")\") ", ";; esac)\"; evil z"}, {"case a in a) ", ";; esac; evil z"},
	{"echo $(ok # ", "\n); evil z"}, {"echo \"$(ok # ", "\nevil y)\"; evil z"}, {"ok # ", "\nevil z"}, {"echo $( (ok ", ") ); evil z"}, {"echo $((ok ", ") ); evil z"}, {"echo $((1 ", ")); evil z"},
	{"ok \"${A:-", "}\"; evil z"}, {"ok ${A#", "}; evil z"}, {"ok \"${A%", "}\"; evil z"}, {"ok \"$'", "'\"; evil z"}, {"ok $'", "'; evil z"}, {"ok $\"", "\"; evil z"},
	{"ok <(ok ", "); evil z"}, {"ok @(a|", "); evil z"}, {"ok !(", "); evil z"}, {"ok \"!", "\"; evil z"}, {"ok !", "; evil z"}, {"ok ^a^", "^; evil z"},
}

var differentialFillers = []string{
	"'", "'", "\"", "\"", "{", "{a,", "{\\',b}", "{b,c}", "{\"b\",c}", "{'b',c}", "\"b\"{c,d}", "'b'{c,d}", "}", "}", ",", ",", "b}", "a", "\\'", "\\\"", "\\\\", "\\", "\\`", " ; evil x ", " ; evil x #", " #", " # it's\n", " # \"\n", " # )\n", " # `\n", "..", "{1..2}",
	"$A", "${A}", "${A:-", "'\"'", "\"'\"", "'`'", "\"\\`\"", "\"\"", "x", " ", "$(ok ", "\"$(ok ", ")\"", "`ok ", "`", "`", ")", "(", ";;", "a)", " esac", "case a in ", "\\{", "\\,", "\\}", "\n", "evil y", "\nE\n", "<<E\n", "!", "!!", "$'", "$'\\''", "$((", "))", "@(a)", "| evil w", "&& evil v",
}

// buildDifferentialScript turns random numbers into a script: either a bent
// base script, a filled frame or a free run of pieces.
func buildDifferentialScript(next func(n int) int) string {
	switch next(7) {
	case 5:
		return buildRedirectionScript(next)
	case 6:
		return buildKeywordScript(next)
	case 0:
		f := differentialFrames[next(len(differentialFrames))]
		s := f[0]
		for i, k := 0, 1+next(9); i < k; i++ {
			s += differentialFillers[next(len(differentialFillers))]
		}
		return s + f[1]
	case 1, 2, 3:
		s := differentialBases[next(len(differentialBases))]
		for i, k := 0, 1+next(3); i < k; i++ {
			at := next(len(s) + 1)
			switch ins := differentialInserts[next(len(differentialInserts))]; next(5) {
			case 0: // replace a few bytes
				end := min(len(s), at+1+next(3))
				s = s[:at] + ins + s[end:]
			case 1: // join with another base
				s = s + ins + differentialBases[next(len(differentialBases))]
			default:
				s = s[:at] + ins + s[at:]
			}
		}
		return s
	}
	var b strings.Builder
	for i, k := 0, 2+next(12); i < k; i++ {
		b.WriteString(differentialPieces[next(len(differentialPieces))])
		if next(4) == 0 {
			b.WriteByte(' ')
		}
	}
	return b.String()
}

// buildRedirectionScript puts numbers and other short words next to redirection
// operators, with and without blanks.
func buildRedirectionScript(next func(n int) int) string {
	pick := func(s ...string) string { return s[next(len(s))] }
	number := func() string {
		return pick("0", "1", "2", "3", "7", "9", "00", "01", "10", "12", "254", "255", "256", "1024", "99999", "2147483646", "2147483647", "2147483648", "4294967296", "4294967297", "1766400000000", "9223372036854775807", "9223372036854775808", "18446744073709551617", "99999999999999999999999", "00000000000000000000001", "0002147483648",
			"-1", "+1", "1_0", "0x1", "1a", "a1", "'1'", "\"1\"", "\\1", "1''", "''1", "\u0661", "{v}", "{1}", "{v}1", "{1,2}", "{1..2}", "$A1", "\"$A\"1", "$(ok)1", "1-", "-", "~1", "=1", "A=1", "[1]", "1*")
	}
	blank := func() string { return pick("", "", "", "", " ", "\t") }
	s := ""
	for i, k := 0, 1+next(2); i < k; i++ {
		s += pick("ok", "ok a", "evil", "evil x", "echo", "cat", "", "A=1 ok", "{ ok a; }", "(ok)")
		for j, n := 0, 1+next(3); j < n; j++ {
			op := pick(">", ">", ">>", "<", "<", ">&", ">&", "<&", "&>", "&>>", ">|", "<>", "<<<", ">&-", "<&-")
			target := ""
			if !strings.HasSuffix(op, "-") {
				target = blank() + pick("f", "/dev/null", "/dev/null", "/dev/null", number(), number(), "-", "2-")
			}
			s += pick(" ", " ", " ", "") + pick("", number(), number(), number()) + blank() + op + target + pick("", " ", " b", number(), " "+number())
		}
		s += pick("; ", "\n", " && ", " | ", " & ")
	}
	return s + pick("evil z", "ok", "ok 5", "ok 2147483648")
}

// buildKeywordScript puts redirections in front of keywords, assignments and
// commands, in the places whose text bash prints and reads a second time.
func buildKeywordScript(next func(n int) int) string {
	pick := func(s ...string) string { return s[next(len(s))] }
	part := func() string {
		s := ""
		for i, k := 0, next(3); i < k; i++ {
			s += pick("<f ", ">f ", "2>&1 ", "&>f ", "<<<x ", "</dev/null ", "2>/dev/null ", ">>f ", "<&- ")
		}
		for i, k := 0, next(3); i < k; i++ {
			s += pick("! ", "! ", "A=1 ", "A= ", "time ", "time -p ", "{ ", "[[ ", "if ", "then ", "else ", "elif ", "fi ", "do ", "done ", "while ", "until ", "for i in a; do ", "case a in a) ", "esac ", "in ", "function ", "coproc ", "select i in a; do ", "f() { ", "'!' ", "\\! ", "\"time\" ", "} ", "-- ")
		}
		s += pick("evil x", "evil x", "evil", "ok", "echo $(evil y)")
		return s + pick("", "", "", "; }", "; fi", "; done", ";; esac", " ]]", " <f", " 2>&1")
	}
	body := part()
	for i, k := 0, next(3); i < k; i++ {
		body += pick("; ", "\n", " && ", " || ", " | ", " & ") + part()
	}
	frame := pick("echo $(@)", "echo \"$(@)\"", "X=$(@)", "echo $(ok; ( @ ))", "echo $({ @; })", "echo $(echo $(@))", "cat <<E\n$(@)\nE", "cat <<<$(@)", "export X=$(@)", "ok <(@)", "ok >(@)", "echo `@`", "@", "echo \"$(if @; then ok; fi)\"")
	return strings.Replace(frame, "@", body, 1)
}

func installedBash(t testing.TB) string {
	t.Helper()
	out, err := exec.Command("/bin/bash", "-c", `echo "$BASH_VERSION"`).Output()
	if err != nil {
		t.Skipf("bash is not installed: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// TestDifferentialAgainstBash compares the gate with bash for a few seconds, or
// for RATCHET_DIFF_SECONDS. The Pod image can hold another version of bash.
func TestDifferentialAgainstBash(t *testing.T) {
	version := installedBash(t)
	secs, _ := strconv.Atoi(os.Getenv("RATCHET_DIFF_SECONDS"))
	if secs <= 0 {
		secs = 4
	}
	seed := time.Now().UnixNano()
	end := time.Now().Add(time.Duration(secs) * time.Second)
	var mu sync.Mutex
	made, live, bad := 0, 0, 0
	var wg sync.WaitGroup
	for n := 0; n < min(8, runtime.NumCPU()); n++ {
		w, rng := newDiffWorker(t), rand.New(rand.NewSource(seed+int64(n)))
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(end) {
				s := buildDifferentialScript(rng.Intn)
				p := ParseCommand(s)
				diff := ""
				if !p.Opaque {
					diff = w.compare(s, p)
				}
				mu.Lock()
				made++
				if !p.Opaque {
					live++
				}
				if diff != "" {
					if bad++; bad <= 15 {
						t.Error(diff)
					}
				}
				stop := bad > 15
				mu.Unlock()
				if stop {
					return
				}
			}
		}()
	}
	wg.Wait()
	t.Logf("bash %s, seed %d: %d scripts made, %d readable ones run in bash, %d differences", version, seed, made, live, bad)
	if live < 50 {
		t.Errorf("only %d scripts were compared, the test says little", live)
	}
}

// TestDifferentialSeesKnownDifferences is the harness's own test: scripts that
// a gate trusting its parser reads wrongly have to show up as differences.
func TestDifferentialSeesKnownDifferences(t *testing.T) {
	installedBash(t)
	w := newDiffWorker(t)
	for _, s := range []string{
		"evil 2147483648>f",
		"evil <&-''",
		"echo \"$\\\n(evil x)\"",
		"cat <<E\nx\n\\\nE\nevil x",
		"cat <<E\nx\nE\\\n\nevil x",
		"cat <<\\\n-E\n\tb\n\tE\nevil x",
		"echo ok \\\r\nevil x",
		"echo $(cat <<'E'\nb\nE evil x; evil c)",
		"echo `echo 'a`; evil x #'`",
		"echo \"`echo 'a\"{\\',b}' ; evil x #'`\"",
		"echo \"$(cat <<-E\nb\n\tE evil x)\"\nE\n)\"",
		"echo \"$(</dev/null ! evil x)\"",
		"echo $(</dev/null ! ! evil x)",
		"X=$(2>&1 time evil x)",
	} {
		if p := ParseCommand(s); !p.Opaque {
			t.Errorf("%q is readable", s)
		}
		blind := ParsedCommand{Commands: []SimpleCommand{{Argv: []string{"cat"}, Raw: "cat"}}}
		if w.compare(s, blind) == "" {
			t.Errorf("%q: the harness did not notice that bash runs evil", s)
		}
	}
}

func FuzzDifferentialAgainstBash(f *testing.F) {
	installedBash(f)
	for i := 0; i < len(differentialBases); i++ {
		f.Add([]byte{1, byte(i), 0, 5, 0, 2})
		f.Add([]byte{1, byte(i), 1, 9, 3, 3, 14, 6, 4})
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		s := buildDifferentialScript(func(n int) int {
			if len(data) == 0 {
				return 0
			}
			v := int(data[0])
			data = data[1:]
			return v % n
		})
		if p := ParseCommand(s); !p.Opaque {
			if diff := newDiffWorker(t).compare(s, p); diff != "" {
				t.Error(diff)
			}
		}
	})
}
