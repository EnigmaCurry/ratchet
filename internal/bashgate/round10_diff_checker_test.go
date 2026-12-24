package bashgate

import (
	"context"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type g9gen struct{ r *rand.Rand }

func (g g9gen) pick(s ...string) string { return s[g.r.Intn(len(s))] }

func (g g9gen) lit() string {
	return g.pick("a", "x", "b c", "-f", "--x=y", "it", "=", "A=b", "a:~", "~", "~/x", "#", "a#b", "{a,b}", "{", "}", "{}", "*", "?", "[a]", "[", "]", "!", "^", "%", "@", "+", ",", ".", "if", "do", "esac", "in", "then", "1", "2", "é", "à", "日", "E", "EF", "a[1]=2", "!!", "=~", "case", "$", "a$", "in)")
}
func (g g9gen) dq(d int) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := g.r.Intn(4); i >= 0; i-- {
		switch g.r.Intn(9) {
		case 0:
			b.WriteString("$(" + g.list(d-1) + ")")
		case 1:
			b.WriteString("`" + g.pick("evil x", "ok a; evil b", "evil \\`ok\\`", "evil \\\"a b\\\"", "evil 'a\"b'", "evil \\\\a", "evil \\$A", "evil '\\$A'", "evil \"a b\"", "ok # c\nevil x") + "`")
		case 2:
			b.WriteString(g.pick("$A", "${A}", "$1", "$@", "$*", "${A}b", "$Ab", "$$", "$!", "$?", "$-", "$#"))
		case 3:
			b.WriteString(g.pick("\\\"", "\\\\", "\\$", "\\`", "\\a", "\\'", "\\\n", "\n", "'", "#", "!", ")", "(", ";", "}"))
		default:
			b.WriteString(g.pick("a", " ", "b c", "~", "*", "E", "{a,b}"))
		}
	}
	return b.String() + "\""
}
func (g g9gen) word(d int) string {
	var b strings.Builder
	for i := g.r.Intn(3); i >= 0; i-- {
		switch n := g.r.Intn(14); {
		case n < 5:
			b.WriteString(strings.ReplaceAll(g.lit(), " ", ""))
		case n < 7:
			b.WriteString("'" + g.pick("a b", "", "\\", "\"", "$(evil q)", "\n", "#", "a\\\nb", "`", "~", ")") + "'")
		case n < 10 && d > 0:
			b.WriteString(g.dq(d))
		case n == 10 && d > 0:
			b.WriteString(g.pick("$(", "$(", "$(", "$(", "<(", ">(") + g.list(d-1) + g.pick(")", "\n)", " )", " # c)\n)", ";)"))
		case n == 11:
			b.WriteString(g.pick("$A", "${A}", "$1", "$@", "`evil x`", "`ok`"))
		default:
			b.WriteString("\\" + g.pick("a", " ", "\"", "'", "\\", "$", "`", "#", "~", "*", "{", ";", "&", "|", "(", ")", "<", "\n", "é"))
		}
	}
	return b.String()
}
func (g g9gen) sp() string { return g.pick(" ", " ", " ", " ", "\t", "  ", " \\\n", " \\\n  ") }
func (g g9gen) simple(d int) string {
	s := ""
	if g.r.Intn(10) == 0 { // bash prints these last when it reads $(...) again
		s = g.pick("<f ", ">f ", "2>&1 ", "</dev/null ", "<<<x ") + g.pick("", "! ", "! ", "! ! ", "time ", "time -p ", "if ", "then ", "{ ", "do ", "esac ", "coproc ", "function ", "[[ ")
	}
	if g.r.Intn(6) == 0 {
		s += g.pick("A", "B_1", "x") + "=" + g.word(d) + " "
	}
	s += g.pick("evil", "evil", "ok", "cmd", "cat", "'evil'", "e\"vi\"l", "\\evil", "git", "echo", "true", ":", "false", "printf x", "test a", "[ a ]", "export Q=1;evil", "cd .;evil")
	for i := g.r.Intn(4); i > 0; i-- {
		s += g.sp() + g.word(d)
	}
	if g.r.Intn(6) == 0 {
		s += " " + g.pick(">f", "2>&1", "&>f", ">>f", "<f", "2>/dev/null", ">&2", "<<<"+g.word(d), "3>&1", "<&-", ">&-", "0<f", "2>f>g", ">|f", "<>f")
	}
	return s
}
func (g g9gen) heredoc(d int) string {
	m := g.pick("E", "EOF", "_x")
	q := g.pick(m, "'"+m+"'", "\""+m+"\"")
	dash := g.pick("", "-")
	b := ""
	for i := g.r.Intn(4); i > 0; i-- {
		b += g.pick("", "\t", " ") + g.pick("a", "evil h", "$(evil h)", "`evil h`", "\\$(evil h)", "\\\\$(evil h)", "it's", "\"", "$A", m+" ", m+"x", " "+m, "\\"+m, "a\\", "a\\\\", ")", "#", "'"+m+"'", "$(evil 'a\nb')", "\\`evil\\`", "{ evil; }", "}", "$(evil h)"+m, "$A"+m, "${A}\t"+m, "$((1))"+m, "echo '$(evil q)'", "'$(evil q)'") + "\n"
	}
	return g.pick("cat", "ok a", "evil") + " <<" + dash + q + g.pick("", "", " b", " | evil p", "; evil s", " && evil s", " # c", " >f", " &", " 2>&1") + "\n" + b + g.pick("", "", "\t") + m + "\n" + g.simple(d)
}
func (g g9gen) cmd(d int) string {
	if d <= 0 {
		return g.simple(0)
	}
	nl := func() string { return g.pick("; ", "\n", "\n\n", " # c '\n", ";\n") }
	switch g.r.Intn(16) {
	case 0:
		return "if " + g.simple(d-1) + nl() + "then " + g.list(d-1) + nl() + g.pick("", "else "+g.list(d-1)+nl(), "elif ok"+nl()+"then "+g.simple(0)+nl()) + "fi"
	case 1:
		return "for i in " + g.word(d-1) + " " + g.word(0) + nl() + "do " + g.list(d-1) + nl() + "done"
	case 2:
		return "case " + g.word(0) + " in " + g.pick("a) ", "(a) ", "a|b) ", "*) ", "'a b') ", "(*) ") + g.list(d-1) + g.pick(";; ", "\n;; ", " ", "\n", ";& ", ";;& ") + g.pick("", "b) evil z;; ", "(esac) evil z;; ", "# c)\n x) ;; ") + "esac"
	case 3:
		return g.pick("{ ", "{\n") + g.list(d-1) + nl() + "}" + g.pick("", " >f", " 2>&1", " <<<x")
	case 4:
		return "(" + g.list(d-1) + g.pick(")", " )", "\n)", " # )\n)")
	case 5:
		return "! " + g.simple(d-1)
	case 6, 7:
		return g.heredoc(d - 1)
	case 8:
		return g.pick("until ok", "while false") + nl() + "do " + g.list(d-1) + nl() + "done"
	}
	return g.simple(d - 1)
}
func (g g9gen) list(d int) string {
	s := g.cmd(d)
	for i := g.r.Intn(3); i > 0; i-- {
		s += g.pick("; ", "\n", " && ", " || ", " | ", " & ", "&&\n", "|\n", " # it's $(\n", " |& ", ";", " # c \\\n", "\n# E\n", "||\n\n") + g.cmd(d)
	}
	return s
}
func (g g9gen) mutate(s string) string {
	for i := g.r.Intn(3); i > 0 && len(s) > 2; i-- {
		at := g.r.Intn(len(s))
		switch g.r.Intn(4) {
		case 0:
			s = s[:at] + s[at+1:]
		case 1:
			to := min(len(s), at+1+g.r.Intn(6))
			s = s[:to] + s[at:to] + s[to:]
		default:
			s = s[:at] + g.pick("'", "\"", "`", "\\", "\\\n", "\n", "$", "(", ")", "#", " #", " ", "{", "}", ";", "&", "|", "<", ">", "!", "=", "~", "E", "\nE\n", "$(", "\t", "-", "<<", "''", "\\\\", "case x in x) ", "esac", "in", "*") + s[at:]
		}
	}
	return s
}

// Own grammar: nested compound commands, comments with quotes, backticks with
// escapes, here-documents everywhere; then byte-level mutations.
func TestG9SB_GrammarDifferential(t *testing.T) {
	secs, _ := strconv.Atoi(os.Getenv("G9_SECS"))
	if secs == 0 {
		secs = 5
	}
	seed := time.Now().UnixNano()
	end := time.Now().Add(time.Duration(secs) * time.Second)
	var mu sync.Mutex
	var wg sync.WaitGroup
	made, live, bad, withEvil := 0, 0, 0, 0
	for n := 0; n < 6; n++ {
		w, g := newDiffWorker(t), g9gen{rand.New(rand.NewSource(seed + int64(n)))}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(end) {
				s := g.mutate(g.list(1 + g.r.Intn(3)))
				p := ParseCommand(s)
				diff := ""
				if !p.Opaque {
					diff = w.compare(s, p)
				}
				mu.Lock()
				made++
				if !p.Opaque {
					live++
					if strings.Contains(s, "evil") {
						withEvil++
					}
				}
				if diff != "" {
					bad++
					if bad <= 25 {
						t.Error(diff)
					}
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	t.Logf("seed=%d made=%d live=%d withEvil=%d bad=%d", seed, made, live, withEvil, bad)
}

// Starter preset, human turn: whatever runs unasked is expanded by bash in a
// folder with hostile file names; the arguments rm really got must not hold a
// recursive or --force option, unless every target is one name below /tmp.
func TestG9SB_RmOracle(t *testing.T) {
	t.Parallel()
	frag := []string{"-r", "-R", "-rf", "-f", "-v", "-i", "-d", "-vr", "-If", "--recursive", "--rec", "--r", "--force", "--fo", "--verbose", "--", "-", "a", "x.log", "./a", "./*.log", "*.log", "*", "./*", "?", "??", "???", "./?*", "[-a]*", "-*", "--*", "./-*", "[a]*", "a*", "a?-r*", "a*b.log", "./[a]*", "a\\ *", "'a '*", "./a\" -r\"*", "'-r'", "\"-\"r", "\\-r", "-'r'f", "-\\r", "-[r]", "-[r]f", "-?", "{-r,a}", "a{,-r}", "~", "~/*", "$HOME/*", "\"$HOME\"/*", "$PWD/*", "..", "../x", "./..", "/tmp/a", "/tmp/a*", "/tmp/a/b", "/tmp/a/", "/tmp/a\\ b", "/tmp/*", "/tmp/./a", "/tmp//a", "/tmp/a/..", "/tmp/.", "/var/tmp/a", "2>/dev/null", ">f", "''", "\"\"", "$X", "\"$X\"", "--preserve-root", "--one-file-system", "--interactive=never", "-rf/tmp/x", "\\\n", "+r", "é*", "[!-]*", "[!a]*", "./{a,b}", "*-r*", "./*' '*", "./*\\ -r*"}
	names := []string{"-rf", "-r", "--recursive", "a -r b.log", "a", "ab", "x.log", "-r.log", "a -rf", "é", "-v", "a b.log"}
	root := t.TempDir()
	bin, cwd := filepath.Join(root, "bin"), filepath.Join(root, "home")
	os.Mkdir(bin, 0o755)
	os.Mkdir(cwd, 0o755)
	os.WriteFile(filepath.Join(bin, "rm"), []byte("#!/bin/bash\nprintf '%s\\0' \"$@\"\n"), 0o755)
	os.Symlink(filepath.Join(bin, "rm"), filepath.Join(cwd, "rm"))
	for _, n := range names {
		os.WriteFile(filepath.Join(cwd, n), nil, 0o644)
	}
	seed := time.Now().UnixNano()
	end := time.Now().Add(25 * time.Second)
	var mu sync.Mutex
	var wg sync.WaitGroup
	made, live, bad := 0, 0, 0
	seen := map[string]bool{}
	for n := 0; n < 6; n++ {
		r := rand.New(rand.NewSource(seed + int64(n)))
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(end) {
				s := []string{"rm", "\\rm", "'rm'", "/bin/rm", "r\"m\""}[r.Intn(5)]
				for i := 1 + r.Intn(4); i > 0; i-- {
					s += " " + frag[r.Intn(len(frag))]
				}
				d := j9(t, s, "", true, StarterPresetRules())
				mu.Lock()
				made++
				dup := seen[s]
				seen[s] = true
				mu.Unlock()
				if d.Action != ActionAllow || dup || tooManyWords(s) {
					continue
				}
				ctx, stop := context.WithTimeout(context.Background(), 20*time.Second)
				c := exec.CommandContext(ctx, "/bin/bash", "-c", limitBash+strings.Replace(strings.Replace(s, "/bin/rm", "rm", 1), ">f", "", 1))
				c.Dir = cwd
				c.Env = []string{"PATH=" + bin, "HOME=" + cwd, "LC_ALL=C.UTF-8"}
				out, _ := c.Output()
				stop()
				rec, force, plain, tmpOnly := false, false, false, true
				refused := false // rm stops at an option it does not know and deletes nothing
				for _, a := range strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00") {
					switch {
					case !plain && a == "--":
						plain = true
					case !plain && strings.HasPrefix(a, "--"):
						name, _, _ := strings.Cut(a, "=")
						rec = rec || strings.HasPrefix("--recursive", name)
						force = force || strings.HasPrefix("--force", name)
					case !plain && len(a) > 1 && a[0] == '-':
						rec = rec || strings.ContainsAny(a, "rR")
						refused = refused || strings.Trim(a[1:], "rRfidvI") != ""
					default:
						rest, ok := strings.CutPrefix(a, "/tmp/")
						if !ok {
							rest, ok = strings.CutPrefix(a, "/var/tmp/")
						}
						tmpOnly = tmpOnly && ok && rest != "" && rest != ".." && !strings.Contains(rest, "/")
					}
				}
				mu.Lock()
				live++
				if (rec || force) && !tmpOnly && !refused {
					if bad++; bad <= 20 {
						t.Errorf("BYPASS %q -> rm %q (%s)", s, out, d.Reason)
					}
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	t.Logf("made=%d live=%d bad=%d", made, live, bad)
}
