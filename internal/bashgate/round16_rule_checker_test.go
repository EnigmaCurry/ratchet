package bashgate

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The exact rule of one writer call must cover only calls that bash runs with
// the same argv, assignments and redirections. bash prints them through a stub.
func TestG15SB_ExactRule(t *testing.T) {
	secs, _ := strconv.Atoi(os.Getenv("G14_SECS"))
	if secs == 0 {
		t.Skip("G14_SECS")
	}
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	pick := func(s ...string) string { return s[r.Intn(len(s))] }
	word := func() string {
		if r.Intn(3) > 0 {
			return pick("a", `\a`, `"a"`, "b", `'~/a'`, `~/a`, `"a b"`, `'a*'`, `a\*`, `a\ b`, "''")
		}
		var b strings.Builder
		for range 1 + r.Intn(3) {
			b.WriteString(pick("a", "b", "a", `\a`, `"a"`, `'b'`, `'a b'`, `a\ b`, `'*'`, `\*`, `"?"`, `~`, `'~'`, `/`, `"~/"`, `~/a`, `''`, `""`, `\\`, `'\'`, `"\\"`, `"\a"`, `=`, "A=", `'A=1'`, `'['`, `\'`, `"'"`, `\"`, `'>'`, `\>`, `"&"`, "-", "é", "é", `'$'`, `\$`, `'#'`, `,`, "\\\n", "'\n'", "1", `'$'\'a\'`, `:~`, `"!"`))
		}
		return b.String()
	}
	form := func() string {
		s := ""
		for r.Intn(5) == 0 {
			s += pick("A=1 ", `A="1" `, "B=a ", `A='1 2' `, `A= `, `A=\* `, `A=a:b `)
		}
		s += pick("cp", "cp", "cp", `'cp'`, `c\p`, "mv", "tee")
		for range 1 + r.Intn(3) {
			s += pick(" ", " ", " ", "  ", "\t", " \\\n") + word()
		}
		for r.Intn(5) == 0 {
			s += pick(" >f", " > f", " 1>f", " 2>f", " >>f", ` >"f"`, " 2>&1", " >&2", " <a", " 0<a", " &>f", " >&f", ` >'f g'`, " 2>/dev/null", " 02>f", " >f1", " 1 >f", ` "2" >f`)
		}
		return pick("", "", "", "", "(", "{ ", "! ") + s
	}
	fix := func(s string) string {
		switch s[0] {
		case '(':
			return s + ")"
		case '{':
			return s + "; }"
		}
		return s + pick("", "", "", "", ";", " &", " #x", "\n", "; true", " | cat", "; cp a b")
	}
	pairs, end := 0, time.Now().Add(time.Duration(secs)*time.Second)
	type pair struct{ a, b, rule string }
	var hits []pair
	for time.Now().Before(end) {
		a := fix(form())
		p := ParseCommand(a)
		if p.Opaque || !p.single || len(p.Commands) != 1 || p.Commands[0].writes == none {
			continue
		}
		rule := ProposeAllowPattern(p.Commands[0])
		if rule == "" {
			continue
		}
		for range 60 {
			b := fix(form())
			q := ParseCommand(b)
			pairs++
			if q.Opaque || len(q.Commands) == 0 {
				continue
			}
			covered := true
			for _, c := range q.Commands {
				if c.writes != none {
					covered = covered && q.single && !hasRuleWildcard(rule) && allowRuleMatches(c, rule)
				} else {
					covered = false
				}
			}
			if covered && a != b {
				hits = append(hits, pair{a, b, rule})
			}
		}
	}
	// Judge the hits with bash: stubs print what they get.
	var in bytes.Buffer
	in.WriteString("cd \"$1\" || exit 1; touch a b\nstub() { printf '%q ' \"$@\" \"A=${A-none}\" \"B=${B-none}\" >&9; readlink /proc/$BASHPID/fd/0 /proc/$BASHPID/fd/1 /proc/$BASHPID/fd/2 >&9; }\ncp() { stub cp \"$@\"; }; mv() { stub mv \"$@\"; }; tee() { stub tee \"$@\"; }\n")
	for _, h := range hits {
		for _, c := range []string{h.a, h.b} {
			fmt.Fprintf(&in, "( eval '%s'; wait ) </dev/null >/dev/null 2>&1; printf '\\n--\\n' >&9\n", strings.ReplaceAll(c, "'", `'\''`))
		}
	}
	dir := t.TempDir()
	out, _ := os.Create(dir + "/out")
	ctx, stop := context.WithTimeout(context.Background(), 2*time.Minute)
	defer stop()
	cmd := exec.CommandContext(ctx, "bash", "-c", limitBash+"exec 9>&3 3>&-; . /dev/stdin", "x", t.TempDir())
	cmd.Stdin, cmd.Env = &in, []string{"HOME=/h", "PATH=/usr/bin"}
	cmd.ExtraFiles = []*os.File{out}
	if err := cmd.Run(); err != nil {
		t.Log(err)
	}
	raw, _ := os.ReadFile(dir + "/out")
	res := strings.Split(string(raw), "\n--\n")
	if len(res) < 2*len(hits) {
		t.Fatalf("bash gave %d results for %d pairs", len(res), len(hits))
	}
	bad, empty := 0, 0
	for i, h := range hits {
		if strings.TrimSpace(res[2*i]) == "" {
			empty++
		}
		if res[2*i] != res[2*i+1] {
			if bad++; bad <= 15 {
				t.Errorf("rule %q from %q covers %q\n %q\n %q", h.rule, h.a, h.b, res[2*i], res[2*i+1])
			}
		}
	}
	t.Logf("%d pairs, %d covered by the other's rule, %d differ, %d ran nothing", pairs, len(hits), bad, empty)
}
