package bashgate

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

type manyWordsProg struct {
	name string
	ws   []string
}

var manyWordsProgs = []manyWordsProg{
	{"fd", strings.Fields("--exec -x -X --exec-batch touch a .")}, {"rg", strings.Fields("--pre --pre=./p --hostname-bin ./p a")},
	{"openssl", strings.Fields("rand -out -config rehash ca b 4")}, {"less", strings.Fields("-o --log-file a")}, {"tree", strings.Fields("-o -R a")},
	{"file", strings.Fields("-C --compile -m a")}, {"ss", strings.Fields("-D -K a")}, {"journalctl", strings.Fields("--rotate --cursor-file -n")}, {"eslint", strings.Fields("--fix -o .")},
	{"cargo", strings.Fields("build --config install -- test a")}, {"kubectl", strings.Fields("get cp --profile --profile=cpu kustomize -o a")},
	{"sqlite3", strings.Fields("a .shell -cmd select x.sql")}, {"ip", strings.Fields("link set netns exec a show")}, {"docker", strings.Fields("run ps --runtime -H exec a cp")},
	{"gh", strings.Fields("alias set repo clone pr list")}, {"npm", strings.Fields("test run exec -- -x a --script-shell")}, {"apt", strings.Fields("list install -o a")},
}

// What runs unasked must also run unasked when every word is written out as bash
// makes it. $X holds a listed option, "$Q" (always quoted) a harmless word; a call with an
// unset variable does not count, since "$NONE"--exec is the stated limit.
func TestG18SB_ManyWords(t *testing.T) {
	secs, _ := strconv.Atoi(os.Getenv("G18_SECS"))
	if secs == 0 {
		secs = 3
	}
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	glue := []string{`\{`, `\[a]*`, `\?*`, "{{.A}}", "{{", "}}", "..", "{", "{", ",", ",", "}", "}", "{,", ",}", `"`, `"`, "'", "'", `\`, "''", `""`, "$X", "${X}", `"$Q"`, `"${Q}"`, `"$@"`, `"$*"`, "$(echo $X)", "`echo $X`", "~", "~/", "-", "--", "=", "{a,b}", "{1..2}", "{w..y}", "${X:-a}", `"${X:-a}"`, "$'-x'", `$"-x"`, "<(true)", "$((1))", "<<<", " <<< ", "a", "x", "$", "#", "!", "\\\n", "*", "?", "[-]", "${X#-}", "$X$X", "}{", "{{", "}}", "\u00a0", "$-", "$!", "$#", "$1", `"${A[@]}"`, "${A[0]}", "{-,--}"}
	var cmds []string
	made := 0
	for end := time.Now().Add(time.Duration(secs) * time.Second); time.Now().Before(end) && len(cmds) < 40000; made++ {
		p := manyWordsProgs[r.Intn(len(manyWordsProgs))]
		var b strings.Builder
		b.WriteString(p.name)
		for n := 1 + r.Intn(4); n > 0; n-- {
			b.WriteByte(' ')
			for k := 1 + r.Intn(6); k > 0; k-- {
				if r.Intn(3) == 0 {
					w := p.ws[r.Intn(len(p.ws))]
					i := r.Intn(len(w) + 1)
					b.WriteString(w[:i] + []string{"", "", glue[r.Intn(len(glue))]}[r.Intn(3)] + w[i:])
				} else {
					b.WriteString(glue[r.Intn(len(glue))])
				}
			}
		}
		if c := b.String(); !tooManyWords(c) && g15decide(c, true, nil).Action == ActionAllow && strings.ContainsAny(c, "{$`<*?[~\\'\"") {
			cmds = append(cmds, c)
		}
	}
	live, limit, star, wrong := manyWordsWrong(t, cmds)
	for _, w := range wrong[:min(len(wrong), 25)] {
		t.Error("runs unasked: " + w)
	}
	t.Logf("%d made, %d allowed, %d calls run in bash, commands excused for one word: %d by a quoted variable, %d by a leading *; %d wrong", made, len(cmds), live, limit, star, len(wrong))
}

// The excuse for one word must not cover another one.
func TestManyWordsExcuseOnlyOneWord(t *testing.T) {
	excused := []string{"fd *", "fd a ''* b", "fd \"\"*x", "fd \"$X\"", "fd '' \"${X}\" a", "less \"$(echo $X)= a\"", "less \"`echo $X`\"", "fd * \"$X\"", "fd *; fd \"$X\""}
	if _, limit, star, wrong := manyWordsWrong(t, excused); limit+star != len(excused) || len(wrong) > 0 {
		t.Errorf("%d and %d excused, wrong: %q", limit, star, wrong)
	}
	caught := []string{"fd ?*exec", "fd \\-*exec", "fd * [-]x", "fd [-]x *", "fd *; fd -?", "fd \"$X\" $X", "fd \"$X\" [-]-exec", "fd \"\"$X", "fd \"$Q\" \"a\" $(echo $X) *", "fd * {-x,a}", "fd a* {-x,a}", "less \"$X\" * --log-file", "fd '*' -x", "fd \\* -x"}
	if _, _, _, wrong := manyWordsWrong(t, caught); len(wrong) != len(caught) {
		t.Errorf("%d of %d reported: %q", len(wrong), len(caught), wrong)
	}
}

// harmlessWords makes the words of c harmless that are stated limits (docs/design.md):
// those that begin with a wildcard * find no name that begins with -, and those that
// begin with X inside double quotes get Q. Everything else stays.
func harmlessWords(c string) (harmless string, star bool) {
	var b strings.Builder
	start, quote := true, byte(0) // start: the word is empty so far
	for i := 0; i < len(c); i++ {
		if quote == '"' && start {
			if x := regexp.MustCompile("^(\\$X\\b|\\$\\{X\\}|\\$\\(echo \\$X\\)|`echo \\$X`)").FindString(c[i:]); x != "" {
				b.WriteString(strings.Replace(x, "X", "Q", 1))
				i, start = i+len(x)-1, false
				continue
			}
		}
		switch ch := c[i]; {
		case quote == 0 && ch == '*' && start:
			b.WriteString("[!-]")
			start, star = false, true
		case strings.HasPrefix(c[i:], "\\\n") && quote != '\'':
			b.WriteByte(ch)
			i++
		case ch == '\\' && quote != '\'' && i+1 < len(c):
			b.WriteByte(ch)
			i++
			start = false
		case quote == 0 && (ch == '"' || ch == '\''):
			quote = ch
		case quote != 0 && ch == quote:
			quote = 0
		case quote == 0 && strings.IndexByte(" \t\n", ch) >= 0:
			start = true
		default:
			start = false
		}
		b.WriteByte(c[i])
	}
	return b.String(), star
}

// manyWordsWrong runs cmds in bash and returns those that make a call which asks when
// its words are written out. A command is excused when it does not with harmlessWords.
func manyWordsWrong(t *testing.T, cmds []string) (live, limit, star int, wrong []string) {
	t.Helper()
	asks := func(calls []string) (string, string) {
		for _, call := range calls {
			if d := g15decide(call, true, nil); d.Action != ActionAllow {
				return call, d.Reason
			}
		}
		return "", ""
	}
	var suspects, harmless []string
	var ran []int
	var stars []bool
	for i, plain := range manyWordsCalls(t, cmds) {
		live += len(plain)
		if call, _ := asks(plain); call != "" {
			h, s := harmlessWords(cmds[i])
			suspects, harmless = append(suspects, cmds[i]), append(harmless, h)
			ran, stars = append(ran, len(plain)), append(stars, s)
		}
	}
	for i, plain := range manyWordsCalls(t, harmless) {
		call, reason := asks(plain)
		switch {
		case call != "" || len(plain) < ran[i]:
			wrong = append(wrong, fmt.Sprintf("%q\n   also as %q (%d of %d calls) it is %q: %s", suspects[i], harmless[i], len(plain), ran[i], call, reason))
		case stars[i]:
			star++
		default:
			limit++
		}
	}
	return
}

// manyWordsCalls returns the calls that bash makes of each command, with every word quoted.
func manyWordsCalls(t *testing.T, cmds []string) [][]string {
	t.Helper()
	var in bytes.Buffer
	in.WriteString("cd \"$1\" || exit 1; for f in a b x -- -x -o -K -D -C --exec --pre=p --config --profile=cpu --fix --rotate --runtime .shell; do : > \"$f\"; done; set -u; set -- q; X=--exec; Q=q; A=(q)\ncommand_not_found_handle() { :; }\n")
	for _, p := range manyWordsProgs {
		in.WriteString(p.name + "() { printf '%s\\0' " + p.name + " \"$@\" >&9; printf '\\n\\0' >&9; }\n")
	}
	for _, c := range cmds {
		in.WriteString("( eval '" + strings.ReplaceAll(c, "'", `'\''`) + "' ) </dev/null >/dev/null 2>&1; printf '\\n--\\n\\0' >&9\n")
	}
	dir, folder := t.TempDir(), t.TempDir()
	out, _ := os.Create(dir + "/out")
	ctx, stop := context.WithTimeout(context.Background(), 2*time.Minute)
	defer stop()
	cmd := exec.CommandContext(ctx, "bash", "-c", limitBash+"exec 9>&3 3>&-; . /dev/stdin", "x", folder)
	cmd.Stdin, cmd.Env = &in, []string{"HOME=/h", "PATH=/nonexistent"}
	cmd.ExtraFiles = []*os.File{out}
	if err := cmd.Run(); err != nil {
		t.Log(err)
	}
	plantedFiles(t, folder, "-x", "-o", "--exec", "--pre=p", "--config", "--profile=cpu", "--rotate", "--runtime")
	raw, _ := os.ReadFile(dir + "/out")
	res := strings.Split(string(raw), "\n--\n\x00")
	if len(res) < len(cmds) {
		t.Fatalf("%d results for %d commands", len(res), len(cmds))
	}
	plain := make([][]string, len(cmds))
	for i := range cmds {
		for _, call := range strings.Split(res[i], "\x00\n\x00") {
			if call == "" {
				continue
			}
			var ws []string
			for _, w := range strings.Split(call, "\x00") {
				ws = append(ws, "'"+strings.ReplaceAll(w, "'", `'\''`)+"'")
			}
			plain[i] = append(plain[i], ws[0][1:len(ws[0])-1]+" "+strings.Join(ws[1:], " "))
		}
	}
	return plain
}
