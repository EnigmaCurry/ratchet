package bashgate

import (
	"bytes"
	"math/rand"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// plantedFiles checks that the names a wildcard could find are there: a test of what
// bash makes of a word shows nothing without them.
func plantedFiles(t *testing.T, folder string, names ...string) {
	t.Helper()
	for _, name := range names {
		if _, err := os.Stat(folder + "/" + name); err != nil {
			t.Fatal(err)
		}
	}
}

// bracesRandom gives random numbers and says when to stop making words. A failure logs
// what repeats it: BRACES_SEED, and BRACES_MADE for the number of words. BRACES_SECS is
// the time to make them in.
func bracesRandom(t *testing.T) (r *rand.Rand, more func(made int) bool) {
	number := func(name string, otherwise int64) int64 {
		s := os.Getenv(name)
		if s == "" {
			return otherwise
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return n
	}
	seed, count, last := number("BRACES_SEED", time.Now().UnixNano()), number("BRACES_MADE", 0), 0
	end := time.Now().Add(time.Duration(number("BRACES_SECS", 3)) * time.Second)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("to repeat: BRACES_SEED=%d BRACES_MADE=%d go test ./internal/bashgate -run '^%s$'", seed, last, t.Name())
		}
	})
	return rand.New(rand.NewSource(seed)), func(made int) bool {
		last = made + 1
		if count > 0 {
			return int64(made) < count
		}
		return time.Now().Before(end)
	}
}

// One word made mostly of braces. When it runs unasked, bash may not make a word of
// it that begins with -, nor several words unless all begin with the same character.
func TestBracesStayOneWord(t *testing.T) {
	r, more := bracesRandom(t)
	ends := []string{"-x", "-f", "--format=", "--pre=", "--exec=", "-o=", "-o", "a", "a=", "=", "$C", `"$C"`, `"$S"`, "${C}", "[{-]", "[-{]", "[-}]", "[!{a]", "?", "?{}", "*", "-*", "-?", "-[{x]", "~/", "~", "a:", "/", "./", `\\-`, `'-'`, "", "@", "+", "..", ",", `\\{`, `\\?`, `\\[`, "}", "]"}
	glue := []string{"[{-]", "[-}]", "-x", "--pre=", "=", "{", "{", "{", "}", "}", "}", ",", ",", "..", "..", ".", `\{`, `\}`, `\,`, `","`, "','", `"{"`, `'}'`, `".."`, `.\.`, `'.'.`, ".\\\n.", ".''.", ",\\\n", "''", `""`, `\`, "-", "-", "--", `\-`, "'-'", "x", "a", "1", "3", "z", "0", "-1",
		"{{.Names}}", "{.items[0]}", "{{json}}", "{a}", "{b,c}", "{1..3}", "{a..c..2}", "{-,x}", "{,}", "{-1..-3}", "{+1..2}", "{01..3}", "{a..-}", "{}", "{@}", "{*}", "{?}", "{[a,b]}", "[,]", "[a,-]", "*", "?", "[!a]", "~", "~/", "~+", "@", "!", "#", "=", ":", "+", "$", `"$C"`, `{"$C"}`, `{"$(echo a,-b)"}`, "{\"`echo a,-b`\"}", `"${C}"`, `{"$S"}`, `"$(echo ,)"`, `"$(echo ..)"`,
		"$C", "{$C}", "${C}", "{${C}}", "$(echo a,-b)", "{$(echo a,-b)}", "{`echo a,-b`}", "$((1,2))", "${C/a/,}", "${C:0:1}", "{${C,}}", "{\"${C,,}\"}", "{$'a,-b'}", "$'\\x2c'", "<(:)", "{<(:)}", "\u00a0", "\uff0c", "\u066b", "\u3001", "é", "\u2025", "%", "^", ";", "|", "'a,-b'", `"a,-b"`, `"1..3"`, "{x}{-a,b}", "@(a,-b)", "+(-)", "!(a)"}
	names := strings.Fields("fd rg less tree file cargo kubectl docker podman journalctl eslint openssl")
	pre := map[string]string{"docker": " ps ", "podman": " ps ", "openssl": " x509 ", "cargo": " test ", "kubectl": " get "}
	cmds := []string{`less ~:z-{+1..2}{"$C"},%,}`} // words with ~ and with /h
	made, multi := 0, 0
	for ; more(made) && len(cmds) < 25000; made++ {
		n := names[r.Intn(len(names))]
		var b strings.Builder
		for k := 1 + r.Intn(9); k > 0; k-- {
			b.WriteString(glue[r.Intn(len(glue))])
		}
		w := b.String()
		if r.Intn(2) == 0 {
			w = ends[r.Intn(len(ends))] + w
		}
		if r.Intn(3) == 0 {
			w += ends[r.Intn(len(ends))]
		}
		if r.Intn(3) == 0 { // the name of a file, with a wildcard in it that has a brace
			w = ""
			for _, c := range []string{"-x", "--pre", "--exec", "--pre=a", "-{}", "--pre={}", "-{a}", "--format={.Names}", "x", "{a}", "{-x}"}[r.Intn(11)] {
				f := string(c)
				switch r.Intn(9) {
				case 0:
					w += "[" + f + "{]"
				case 1:
					w += "[{" + f + "]"
				case 2:
					w += "[}" + f + "]"
				case 3:
					w += []string{"?", "*", "[!}]", "[!{a]", "[+-}]"}[r.Intn(5)]
				case 4:
					w += []string{"'" + f + "'", `"` + f + `"`, `\` + f, "''" + f, `[\` + f + `\{]`, "['" + f + "{']"}[r.Intn(6)]
				default:
					w += f
				}
			}
		}
		if !strings.ContainsAny(w, "{}") {
			continue
		}
		sp := pre[n]
		if sp == "" {
			sp = " "
		}
		if c := n + sp + w; g15decide(c, true, nil).Action == ActionAllow || os.Getenv("BRACES_CONTROL") != "" && !ParseCommand(c).Opaque {
			cmds = append(cmds, c)
		}
	}
	for _, env := range [][]string{{"LC_ALL=C.UTF-8"}, {"LC_ALL=C"}} {
		var in bytes.Buffer
		in.WriteString("cd \"$1\" || exit 1; for f in a b x -x --pre --exec --pre=a -{} --pre={} -{a} --format={.Names} -- , .. '{a}' '{-x}' '{a,-b}' ',-x' '{x' '}' '{.Names}'; do : > \"$f\"; done; C='a,-b'; S='1..3'; set -- 'q,-r' s\ncommand_not_found_handle() { :; }\n")
		for _, n := range names {
			in.WriteString(n + "() { printf '%s\\0' " + n + " \"$@\" >&9; printf '\\n\\0' >&9; }\n")
		}
		for i, c := range cmds {
			in.WriteString("printf '\\1%d\\1' " + strconv.Itoa(i) + " >&9; ( eval '" + strings.ReplaceAll(c, "'", `'\''`) + "'; wait ) </dev/null >/dev/null 2>&1\n")
		}
		dir, folder := t.TempDir(), t.TempDir()
		out, _ := os.Create(dir + "/out")
		cmd := exec.Command("bash", "-c", "exec 9>&3 3>&-; . /dev/stdin", "x", folder)
		cmd.Stdin, cmd.Env = &in, append([]string{"HOME=/h", "PATH=/nonexistent"}, env...)
		cmd.ExtraFiles = []*os.File{out}
		if err := cmd.Run(); err != nil {
			t.Log(err)
		}
		plantedFiles(t, folder, "-x", "--pre", "--exec", "--pre=a", "-{}", "--pre={}", "-{a}", "{a}", "{-x}", "{a,-b}")
		raw, _ := os.ReadFile(dir + "/out")
		res, seen := make([]string, len(cmds)), 0
		for f := strings.Split(string(raw), "\x01"); len(f) > 2; f = f[2:] {
			i, err := strconv.Atoi(f[1])
			if err != nil || i >= len(cmds) {
				t.Fatalf("odd output %q", f[1])
			}
			res[i], seen = f[2], seen+1
		}
		if seen != len(cmds) {
			t.Fatalf("%d results for %d commands", seen, len(cmds))
		}
		bad, live, begin, star, quoted := 0, 0, 0, 0, 0
		for i, c := range cmds {
			for _, call := range strings.Split(res[i], "\x00\n\x00") {
				ws := strings.Split(call, "\x00")
				if call == "" {
					continue
				}
				live++
				from := 1
				if pre[ws[0]] != "" {
					from = 2
				}
				if len(ws) <= from {
					continue
				}
				ws = ws[from:]
				wrong := false
				word := strings.TrimLeft(strings.TrimSpace(strings.SplitN(c, " ", 2)[1]), " ")
				if p := strings.TrimSpace(pre[strings.Fields(c)[0]]); p != "" {
					word = strings.TrimSpace(strings.TrimPrefix(word, p))
				}
				typed := strings.TrimLeft(strings.ReplaceAll(word, "\\\n", ""), `'"\`) // an option that stands there as such is not hidden
				// bash writes ~ out in some of the words and not in others (~:{a,}): a / for a ~.
				home := strings.HasPrefix(strings.ReplaceAll(word, "\\\n", ""), "~")
				first := func(w string) byte {
					if home && w[0] == '/' {
						return '~'
					}
					return w[0]
				}
				for _, w := range ws {
					wrong = wrong || strings.HasPrefix(w, "-") && (len(ws) > 1 || !strings.HasPrefix(typed, "-")) || len(ws) > 1 && (w == "" || ws[0] == "" || first(w) != first(ws[0]))
				}
				if strings.HasPrefix(ws[0], "{") {
					begin++
				}
				if len(ws) > 1 {
					multi++
				}
				if !wrong {
					continue
				}
				if s := strings.NewReplacer("''", "", `""`, "", "\\\n", "").Replace(word); strings.HasPrefix(s, "*") {
					star++ // stated limit
					continue
				} else if strings.HasPrefix(s, `"$`) || strings.HasPrefix(s, "\"`") {
					quoted++ // stated limit: a word that begins with a quoted variable
					if quoted <= 3 {
						t.Logf("quoted start: %q is %q", c, ws)
					}
					continue
				}
				if bad++; bad <= 20 {
					t.Errorf("%v %q is %q", env, c, ws)
				}
			}
		}
		t.Logf("%v: %d made, %d allowed, %d calls run in bash, %d begin with a brace, %d became several, limits: %d leading *, %d quoted start; %d wrong", env, made, len(cmds), live, begin, multi, star, quoted, bad)
	}
}
