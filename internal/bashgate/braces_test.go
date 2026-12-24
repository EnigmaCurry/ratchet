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
	"unicode"

	"mvdan.cc/sh/v3/syntax"

	"github.com/EnigmaCurry/ratchet/internal/model"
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

// maxExpandedWords is how many words a generated command may become in bash. {1..99999} or
// {A..z}{A..z}{A..z}{A..z} takes all memory of the machine.
const maxExpandedWords = 10000

// limitBash goes in front of a script that runs generated commands.
const limitBash = "ulimit -v 2000000 || exit 1; "

// tooManyWords reports whether bash could make more words of a command than that. It counts
// without expanding, and rather too many: a comma doubles, two ends multiply by the way
// between them, in quotes or not.
func tooManyWords(cmd string) bool {
	if !strings.Contains(cmd, "{") {
		return false
	}
	words := int64(1)
	times := func(n int64) bool {
		if n > maxExpandedWords {
			return false
		}
		words *= max(n, 1)
		return words <= maxExpandedWords
	}
	plain := strings.NewReplacer("\\\n", "", "\\", "", "'", "", `"`, "").Replace(cmd)
	for range strings.Count(plain, ",") {
		if !times(2) {
			return true
		}
	}
	inEnd := func(r rune) bool { return r == '-' || r == '+' || unicode.IsLetter(r) || unicode.IsDigit(r) }
	parts := strings.Split(plain, "..")
	for i := 1; i < len(parts); i++ {
		left, right := parts[i-1], parts[i]
		left = left[len(strings.TrimRightFunc(left, inEnd)):]
		right = right[:len(right)-len(strings.TrimLeftFunc(right, inEnd))]
		if left == "" || right == "" {
			continue
		}
		way := int64('z' - 'A' + 1)
		if strings.Trim(left+right, "+-0123456789") == "" {
			a, errA := strconv.ParseInt(left, 10, 32)
			b, errB := strconv.ParseInt(right, 10, 32)
			if errA != nil || errB != nil {
				return true
			}
			way = max(a-b, b-a) + 1
		}
		if !times(way) {
			return true
		}
	}
	return false
}

func TestTooManyWords(t *testing.T) {
	for cmd, want := range map[string]bool{
		"echo {1..10000}": false, "echo {1..10001}": true, "echo {10001..1}": true, "echo {-9000..9000}": true, "echo {0..99999999999999999999}": true, "echo {1..'9'999\\9}": true,
		"echo {A..z}{A..z}": false, "echo {A..z}{A..z}{A..z}": true, "echo {1..200}{1..200}": true, "echo {1..3..2}": false, "echo a..b ../c 1..99999": false,
		"echo {a,b}{c,d}": false, "echo " + strings.Repeat("{a,b}", 13): false, "echo " + strings.Repeat("{a,b}", 14): true, "echo {{1..200},{1..200}}": true, "echo {1..3": false,
	} {
		if tooManyWords(cmd) != want {
			t.Errorf("%q: %v", cmd, !want)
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

// TestDollarInBraces: bash expands braces before variables, so a $ in or next to them can
// come to stand in front of a name, a * or a brace.
func TestDollarInBraces(t *testing.T) {
	for _, cmd := range []string{
		"podman ps '}'{a..c..2}{{json}}$,.-1}*", // found by TestBracesStayOneWord
		"podman ps a{$,b}*", "rg a{$,b}@", "echo a{$,b}HOME", "echo {b,$}HOME", "echo {$,b}{HOME}", "echo {x,y$}1", "echo {1..2}$,HOME",
		"X='$(id)'; echo {$,b}{X@P}", "echo {$,b}{X:=a}", "echo {b,$}{X[1]}", "echo {$,b}'a\x41'", `echo {$,b}"a"`, `echo {\\$,b}HOME`, "echo {a..$}HOME", "echo a{'$',$}HOME",
		`echo $"{a,b}"`, "ls {$,b}HOME", "git add a{$,b}HOME", "echo $(echo {$,b}HOME)", "for f in {$,b}HOME; do echo a; done", "echo a{{$,b},c}*",
		// What stands between Z and a: bash runs m in the first two, and reads SEC.
		`echo b{a..Z..5}'$(m)'\'`, `X='$(m)'; echo b{Z..a}\${X@P}`, `echo b{a..Z..5}\$SEC`, `echo b{a..Z..-5}'$(m)'\'`, `echo b{a..Z..+5}'$(m)'\'`, `echo b{a..Z..05}'$(m)'\'`,
		`echo b{{a..Z..5},x}'$(m)'\'`, `echo b{x,{a..Z..5}}'$(m)'\'`, `echo {a..Z..5}'$(m)'\'`, `podman ps b{a..Z..5}'$(m)'\'`, `less b{a..Z..5}'$(m)'\'`, `rg b{a..Z..5}'$(m)'\'`,
		`make b{a..Z..5}'$(m)'\'`, `echo "$(echo b{a..Z..5}'$(m)'\')"`, `for f in b{a..Z..5}'$(m)'\'; do echo x; done`, `export A=b{a..Z..5}'$(m)'\'`, "echo b{a..Z}m", "echo {A..z}", "echo $C{Z..a}", `echo \\{a..Z}`,
	} {
		if d := g15decide(cmd, true, []model.BashApprovalRule{{Action: "allow", Pattern: "*"}}); d.Action != ActionAsk {
			t.Errorf("%q runs without asking", cmd)
		}
	}
	for _, cmd := range []string{
		"rg a{2}$", "rg x{a,b}$", "rg x{1..3}$", "echo {a,b}$", `echo a{\$,b}HOME`, "echo a{'$',b}HOME", `echo a{"$",b}HOME`, "podman ps --format={{.ID}}$x{{.Names}}", "echo $x{a}", "echo {a,b} $,HOME", "echo a{2}$.b", "echo {a..c}{A..C}{1..9}{01..10}{z..a}{Z..A..5}", `echo {"a"..Z}`, "echo {a..'Z'..5}", `echo {a..\Z}`, `echo \{a..Z}`, "echo {aa..Z}", "echo a..Z{b}",
	} {
		if d := g15decide(cmd, true, nil); ParseCommand(cmd).Opaque || d.Action == ActionAsk && !strings.HasPrefix(cmd, "podman") {
			t.Errorf("%q asks: %s", cmd, d.Reason)
		}
	}
}

// TestRangeShownAsTyped: the reason shows the range as it stands in the command.
func TestRangeShownAsTyped(t *testing.T) {
	for cmd, want := range map[string]string{
		`echo b{a..Z..\5}`: `{a..Z..\5}`, `echo \é\{x{Z..a..\é\}}{b}`: `{Z..a..\é\}}`, "echo b{a..Z}c": "{a..Z}",
	} {
		d := g15decide(cmd, true, nil)
		if d.Action != ActionAsk || !strings.Contains(d.Reason, fmt.Sprintf("(%q)", want)) || !strings.Contains(d.Reason, "can have a backslash") {
			t.Errorf("%q: %s", cmd, d.Reason)
		}
	}
}

// TestLetterRanges tries every range between two letters in bash: one whose words have
// anything but letters asks, and one between two small or two capital letters runs.
func TestLetterRanges(t *testing.T) {
	const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	var words []string
	for _, a := range letters {
		for _, b := range letters {
			for _, step := range []string{"", "..5", "..-7", "..58"} {
				words = append(words, "{"+string(a)+".."+string(b)+step+"}")
			}
		}
	}
	var in strings.Builder
	for _, w := range words {
		in.WriteString("printf '\\1'; ( eval 'printf %s " + w + "' ) 2>&1\n")
	}
	ctx, stop := context.WithTimeout(context.Background(), 2*time.Minute)
	defer stop()
	cmd := exec.CommandContext(ctx, "bash", "-c", limitBash+". /dev/stdin")
	cmd.Stdin, cmd.Env = strings.NewReader(in.String()), []string{"PATH=/nonexistent", "LC_ALL=C.UTF-8"}
	raw, _ := cmd.Output()
	out := strings.Split(string(raw), "\x01")[1:]
	if len(out) != len(words) {
		t.Fatalf("%d results for %d words", len(out), len(words))
	}
	clean, mixed := 0, 0
	for i, w := range words {
		other := strings.Trim(out[i], letters) != "" || out[i] == ""
		small := func(at int) bool { return w[at] >= 'a' }
		asks := ParseCommand("echo " + w).Opaque
		if asks != (small(1) != small(4)) || other && !asks {
			t.Errorf("%s asks: %v, in bash %q", w, asks, out[i])
		}
		if other {
			mixed++
		} else if asks {
			clean++
		}
	}
	t.Logf("%d ranges, %d with other characters, %d ask without one", len(words), mixed, clean)
}

// TestBracesMakeNoVariable: a word with braces that runs, and has no variable as the gate
// reads it, is the same in two shells in which every variable differs.
func TestBracesMakeNoVariable(t *testing.T) {
	r, more := bracesRandom(t)
	glue := []string{"$", "$", "$", "{", "{", "{", "}", "}", "}", ",", ",", ",", "..", "{$,a}", "{a,$}", "{a$,b}", "{{json}}$,", "{a..c..2}", "{{a,b},c}", "{a,{b,c}}", "{1..2}", "{a..$}", "{a..Z..5}", "{a..Z}", "{Z..a}", "{A..z..29}", "{z..A..-1}", "{a..Z", "{Z..a..", "{a..c..2}", "{C..A}", "..5}", "'$(m)'", "'$(m)'\\'", "'`m`'", `\$C`, `\${C}`, "'$C'", `"\$C"`, `"\$(m)"`, "\\`m\\`",
		"C", "HOME", "{C}", "{C@P}", "{C:-a}", "{C[0]}", "{#C}", "{!C}", "*", "@", "#", "?", "-", "!", "0", "1", "_", "[", "]", "a", "/", "=", ":", "'$'", `"$"`, `\$`, `\\`, `\{`, `\,`, "'{'", "'}'", `"}"`, "'a'", `"C"`, "''", `""`, "'a\x41'"}
	const batch = 4000
	made, ran, several, bad, begun := 0, 0, 0, 0, time.Now()
	for more(made) {
		var words []string
		for ; len(words) < batch && more(made); made++ {
			var b strings.Builder
			for k := 2 + r.Intn(8); k > 0; k-- {
				b.WriteString(glue[r.Intn(len(glue))])
			}
			w := b.String()
			if !strings.Contains(w, "$") || !strings.ContainsAny(w, "{}") {
				continue
			}
			p := ParseCommand("echo " + w)
			if p.Opaque || hasVariable("echo "+w) || tooManyWords(w) {
				continue
			}
			words = append(words, w)
		}
		var in strings.Builder
		in.WriteString("p() { printf '%s\\0' \"$@\"; }; m() { echo \"$C\"; }\n")
		for i, w := range words {
			in.WriteString("printf '\\1%d\\1' " + strconv.Itoa(i) + "; ( eval '" + strings.ReplaceAll("p "+w, "'", `'\''`) + "' ) </dev/null 2>&1\n")
		}
		folder := t.TempDir()
		var out [2][]string
		for i, value := range []string{"one", "two"} {
			script := "set -- " + value + strings.Repeat(" b", i) + "\n" + in.String()
			ctx, stop := context.WithTimeout(context.Background(), 2*time.Minute)
			defer stop()
			cmd := exec.CommandContext(ctx, "bash", "-c", limitBash+"cd \"$1\" || exit 1; . /dev/stdin", value, folder)
			cmd.Stdin, cmd.Env = strings.NewReader(script), []string{"HOME=/" + value, "PATH=/nonexistent", "C=" + value, "a=" + value, "b=" + value, "x=" + value, "LC_ALL=C.UTF-8"}
			raw, _ := cmd.Output()
			out[i] = strings.Split(string(raw), "\x01")
			if len(out[i]) != 2*len(words)+1 {
				t.Fatalf("%d parts for %d words", len(out[i]), len(words))
			}
		}
		for i, w := range words {
			ran++
			a, b := out[0][2*i+2], out[1][2*i+2]
			if strings.Count(a, "\x00") > 1 {
				several++
			}
			if a != b {
				if bad++; bad <= 20 {
					t.Errorf("%q is %q and %q", w, a, b)
				}
			}
		}
		if t.Failed() {
			break
		}
	}
	t.Logf("%d made, %d run in bash, %d became several, %d wrong, %v", made, ran, several, bad, time.Since(begun).Round(time.Second))
}

// hasVariable reports whether the parser sees a variable in the command.
func hasVariable(cmd string) bool {
	f, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(cmd), "")
	found := err != nil
	if err == nil {
		syntax.Walk(f, func(n syntax.Node) bool {
			if _, ok := n.(*syntax.ParamExp); ok {
				found = true
			}
			return true
		})
	}
	return found
}

// One word made mostly of braces. When it runs unasked, bash may not make a word of
// it that begins with -, nor several words unless all begin with the same character.
func TestBracesStayOneWord(t *testing.T) {
	r, more := bracesRandom(t)
	ends := []string{"-x", "-f", "--format=", "--pre=", "--exec=", "-o=", "-o", "a", "a=", "=", "$C", `"$C"`, `"$S"`, "${C}", "[{-]", "[-{]", "[-}]", "[!{a]", "?", "?{}", "*", "-*", "-?", "-[{x]", "~/", "~", "a:", "/", "./", `\\-`, `'-'`, "", "@", "+", "..", ",", `\\{`, `\\?`, `\\[`, "}", "]"}
	glue := []string{"[{-]", "[-}]", "-x", "--pre=", "=", "{", "{", "{", "}", "}", "}", ",", ",", "..", "..", ".", `\{`, `\}`, `\,`, `","`, "','", `"{"`, `'}'`, `".."`, `.\.`, `'.'.`, ".\\\n.", ".''.", ",\\\n", "''", `""`, `\`, "-", "-", "--", `\-`, "'-'", "x", "a", "1", "3", "z", "0", "-1",
		"{{.Names}}", "{.items[0]}", "{{json}}", "{a}", "{b,c}", "{1..3}", "{a..c..2}", "{-,x}", "{,}", "{-1..-3}", "{+1..2}", "{01..3}", "{a..-}", "{}", "{@}", "{*}", "{?}", "{[a,b]}", "[,]", "[a,-]", "*", "?", "[!a]", "~", "~/", "~+", "@", "!", "#", "=", ":", "+", "$", `"$C"`, `{"$C"}`, `{"$(echo a,-b)"}`, "{\"`echo a,-b`\"}", `"${C}"`, `{"$S"}`, `"$(echo ,)"`, `"$(echo ..)"`,
		"$C", "{$C}", "${C}", "{${C}}", "$(echo a,-b)", "{$(echo a,-b)}", "{`echo a,-b`}", "$((1,2))", "${C/a/,}", "${C:0:1}", "{${C,}}", "{\"${C,,}\"}", "{$'a,-b'}", "$'\\x2c'", "<(:)", "{<(:)}", "\u00a0", "\uff0c", "\u066b", "\u3001", "é", "\u2025", "%", "^", ";", "|", "'a,-b'", `"a,-b"`, `"1..3"`, "{x}{-a,b}", "$", "$", "$,", "{$,x}", "{x,$}", "{{json}}$,", "{{a,b},c}", "{a,{b,-c}}", "{a..c..2}", "{a..Z..5}", "{Z..a..7}", "{A..z..29}", "{a..Z", "..5}", "'$(echo a,-b)'", "'$(echo a,-b)'\\'", `\$C`, "*", "?", "@", "C", "HOME", "'{'", "'}'", "'$'", `\$`, "@(a,-b)", "+(-)", "!(a)"}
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
		if !strings.ContainsAny(w, "{}") || tooManyWords(w) {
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
		ctx, stop := context.WithTimeout(context.Background(), 5*time.Minute)
		defer stop()
		cmd := exec.CommandContext(ctx, "bash", "-c", limitBash+"exec 9>&3 3>&-; . /dev/stdin", "x", folder)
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
