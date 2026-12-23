package bashgate

import (
	"bytes"
	"math/rand"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// What runs unasked must also run unasked when every word is written out as bash
// makes it. $X holds a listed option, "$Q" (always quoted) a harmless word; a call with an
// unset variable does not count, since "$NONE"--exec is the stated limit.
func TestG18SB_ManyWords(t *testing.T) {
	secs, _ := strconv.Atoi(os.Getenv("G18_SECS"))
	if secs == 0 {
		secs = 3
	}
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	type prog struct {
		name string
		ws   []string
	}
	progs := []prog{
		{"fd", strings.Fields("--exec -x -X --exec-batch touch a .")}, {"rg", strings.Fields("--pre --pre=./p --hostname-bin ./p a")},
		{"openssl", strings.Fields("rand -out -config rehash ca b 4")}, {"less", strings.Fields("-o --log-file a")}, {"tree", strings.Fields("-o -R a")},
		{"file", strings.Fields("-C --compile -m a")}, {"ss", strings.Fields("-D -K a")}, {"journalctl", strings.Fields("--rotate --cursor-file -n")}, {"eslint", strings.Fields("--fix -o .")},
		{"cargo", strings.Fields("build --config install -- test a")}, {"kubectl", strings.Fields("get cp --profile --profile=cpu kustomize -o a")},
		{"sqlite3", strings.Fields("a .shell -cmd select x.sql")}, {"ip", strings.Fields("link set netns exec a show")}, {"docker", strings.Fields("run ps --runtime -H exec a cp")},
		{"gh", strings.Fields("alias set repo clone pr list")}, {"npm", strings.Fields("test run exec -- -x a --script-shell")}, {"apt", strings.Fields("list install -o a")},
	}
	glue := []string{`\{`, `\[a]*`, `\?*`, "{{.A}}", "{{", "}}", "..", "{", "{", ",", ",", "}", "}", "{,", ",}", `"`, `"`, "'", "'", `\`, "''", `""`, "$X", "${X}", `"$Q"`, `"${Q}"`, `"$@"`, `"$*"`, "$(echo $X)", "`echo $X`", "~", "~/", "-", "--", "=", "{a,b}", "{1..2}", "{w..y}", "${X:-a}", `"${X:-a}"`, "$'-x'", `$"-x"`, "<(true)", "$((1))", "<<<", " <<< ", "a", "x", "$", "#", "!", "\\\n", "*", "?", "[-]", "${X#-}", "$X$X", "}{", "{{", "}}", "\u00a0", "$-", "$!", "$#", "$1", `"${A[@]}"`, "${A[0]}", "{-,--}"}
	var cmds []string
	made := 0
	for end := time.Now().Add(time.Duration(secs) * time.Second); time.Now().Before(end) && len(cmds) < 40000; made++ {
		p := progs[r.Intn(len(progs))]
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
		if c := b.String(); g15decide(c, true, nil).Action == ActionAllow && strings.ContainsAny(c, "{$`<*?[~\\'\"") {
			cmds = append(cmds, c)
		}
	}
	var in bytes.Buffer
	in.WriteString("cd \"$1\" || exit 1; for f in a b x -- -x -o -K -D -C --exec --pre=p --config --profile=cpu --fix --rotate --runtime .shell; do : > \"$f\"; done; set -u; set -- q; X=--exec; Q=q; A=(q)\ncommand_not_found_handle() { :; }\n")
	for _, p := range progs {
		in.WriteString(p.name + "() { printf '%s\\0' " + p.name + " \"$@\" >&9; printf '\\n\\0' >&9; }\n")
	}
	for _, c := range cmds {
		in.WriteString("( eval '" + strings.ReplaceAll(c, "'", `'\''`) + "' ) </dev/null >/dev/null 2>&1; printf '\\n--\\n\\0' >&9\n")
	}
	dir, folder := t.TempDir(), t.TempDir()
	out, _ := os.Create(dir + "/out")
	cmd := exec.Command("bash", "-c", "exec 9>&3 3>&-; . /dev/stdin", "x", folder)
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
	bad, live, limit, star := 0, 0, 0, 0
	leadingStar := regexp.MustCompile("[ \\t](''|\"\"|\\\\\n)*\\*")
	for i, c := range cmds {
		for _, call := range strings.Split(res[i], "\x00\n\x00") {
			if call == "" {
				continue
			}
			live++
			var ws []string
			for _, w := range strings.Split(call, "\x00") {
				ws = append(ws, "'"+strings.ReplaceAll(w, "'", `'\''`)+"'")
			}
			plain := ws[0][1:len(ws[0])-1] + " " + strings.Join(ws[1:], " ")
			if d := g15decide(plain, true, nil); d.Action != ActionAllow {
				if strings.Contains(call, "\x00--exec") && strings.Contains(c, `"`) && strings.Contains(c, "X") {
					limit++ // may be the documented "$X"
					continue
				}
				if leadingStar.MatchString(c) {
					star++ // the other stated limit, a word that begins with *
					continue
				}
				if bad++; bad <= 25 {
					t.Errorf("runs unasked: %q\n   is %q: %s", c, plain, d.Reason)
				}
			}
		}
	}
	t.Logf("%d made, %d allowed, %d calls run in bash, %d by a quoted variable, %d by a leading *, %d wrong", made, len(cmds), live, limit, star, bad)
}
