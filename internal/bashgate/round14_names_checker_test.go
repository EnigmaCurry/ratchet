package bashgate

import (
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

var g13Writers = []string{"cp a b", "mv a b", "ln -s a b", "install a b", "tee f", "truncate -s 0 a", "patch -p1", "curl -s U", "wget -q U", "scp a h:b", "rsync a b", "sftp h:a", "tar xf a", "unzip a", "git clone U", "git -C d worktree add x", "git init", "git submodule update", "go install ./a", "cargo install a", "go -C d install a", "cargo +nightly -q install a", "go @I ./a", "go -C d @I ./a", "cargo -q @I a", "cargo +nightly @I a", "cargo --locked @I a", "go -C=d @I a", "git @C U", "git -C d @C U",
	"sort -o a b", "sort @O a b", "sort -ro a b", "uniq a b", "uniq -c a b", "shuf @O a b", "iconv @O a b", "gsort -uo a b", "gzip a", "cpio -i", "zip a b", "dpkg-deb -x a b", "kubectl cp p:a b", "kubectl -n x cp p:a b", "kubectl @K p:a b", "gcp a b", "gtar xf a", "wget2 -q U", "hub clone U",
	"curl -so f U", "curl -s U -O", "curl -D f U", "curl -fsSLof U", "curl @O f U", "curl @O - U", "curl -s @O /dev/null U", "curl -o- U", "curl --output /dev/null U", "curl -o - -O U"}
var g13Tabled = []string{"git status", "git --version", "curl -s U", "wget -q U", "ssh h ls", "scp h:a b", "sftp h:a", "rsync a b", "tar tf a", "kubectl get pods", "terraform plan", "doctl account get", "git log -1", "hub status", "slogin h ls", "gtar tf a"}

// g13Runs reports whether the executed commands hold a writer and another tabled
// program, and whether they hold a writer that asks also alone.
func g13Runs(executed []string) (pair, lone bool) {
	var w, tab []int
	defer func() {
		for _, i := range w {
			a := strings.Split(executed[i], argSep)
			prints := a[0] == "curl"
			for k, x := range a[1:] {
				if x == "-o" && k+2 < len(a) && (a[k+2] == "-" || a[k+2] == "/dev/null") {
					continue
				}
				prints = prints && x != "-o" && x != "-so" && x != "-O" && x != "-D" && x != "-fsSLof"
			}
			lone = lone || !prints
		}
	}()
	for i, e := range executed {
		a := strings.Split(e, argSep)
		switch a[0] {
		case "gcp", "gtar", "gsort":
			a[0] = a[0][1:]
		case "hub":
			a[0] = "git"
		case "slogin":
			a[0] = "ssh"
		case "wget2":
			a[0] = "wget"
		}
		sub := func(takes ...string) string {
			for k := 1; k < len(a); k++ {
				skip := false
				for _, t := range takes {
					skip = skip || a[k] == t
				}
				if skip {
					k++
				} else if a[k] != "" && !strings.HasPrefix(a[k], "-") && !strings.HasPrefix(a[k], "+") {
					return a[k]
				}
			}
			return ""
		}
		switch a[0] {
		case "cp", "mv", "ln", "install", "tee", "truncate", "patch", "curl", "wget", "scp", "rsync", "sftp", "tar", "unzip", "gzip", "cpio", "zip", "dpkg-deb":
			w = append(w, i)
		case "git":
			switch sub("-C", "-c", "--git-dir", "--work-tree", "--namespace") {
			case "clone", "init", "worktree", "submodule":
				w = append(w, i)
			}
		case "sort", "shuf", "iconv":
			for _, x := range a[1:] {
				if x == "-o" || x == "-ro" || x == "-uo" {
					w = append(w, i)
					break
				}
			}
		case "uniq":
			if n := len(a); n > 2 && !strings.HasPrefix(a[n-2], "-") {
				w = append(w, i)
			}
		case "kubectl":
			if sub("-n") == "cp" {
				w = append(w, i)
			}
		case "go", "cargo":
			if sub("-C", "--config", "--color", "-Z") == "install" {
				w = append(w, i)
			}
		}
		switch a[0] {
		case "git", "kubectl", "terraform", "doctl", "tar", "rsync", "ssh", "scp", "sftp", "curl", "wget":
			tab = append(tab, i)
		}
	}
	for _, i := range w {
		for _, j := range tab {
			if i != j {
				return true, lone
			}
		}
	}
	return false, lone
}

type g13 struct {
	g9gen
	bin string
}

func (g g13) spell(cmd string) string {
	name, rest, _ := strings.Cut(cmd, " ")
	if g.r.Intn(3) == 0 {
		rest = strings.ReplaceAll(rest, "install", g.pick("install", "'install'", "inst\\all", "\"inst\"all", "$I", "\"$I\"", "$(echo install)", "{install,-v}", "i\\\nnstall"))
		rest = strings.Replace(rest, "clone", g.pick("clone", "'clone'", "cl\\one", "$C", "\"$C\"", "{clone,-q}"), 1)
	}
	rest = strings.ReplaceAll(strings.ReplaceAll(rest, "@I", g.pick("install", "$I", "\"$I\"", "\"${I}\"", "{install,-v}", "$(echo install)", "inst*", "\"$I\"\"\"", "${NONE}install", "in\"$NONE\"stall")), "@C", g.pick("clone", "$C", "\"$C\"", "{clone,-q}", "$(echo clone)"))
	rest = strings.ReplaceAll(rest, "@O", g.pick("-o", "'-o'", "$O", "\"$O\"", "{-o,-s}", "-\"$NONE\"o", "\\-o"))
	rest = strings.ReplaceAll(rest, "@K", g.pick("cp", "$K", "\"$K\"", "{cp,-v}", "c\"$NONE\"p"))
	a, b := name[:1], name[1:]
	n := name
	if g.r.Intn(2) == 0 {
		n = g.pick("'"+name+"'", "\""+name+"\"", "\\"+name, a+"\\"+b, a+"''"+b, a+"\""+b+"\"", "'"+a+"'"+b, "$'"+name+"'", "$\""+name+"\"", a+"\\\n"+b, "\\\n"+name, "$N", "\"$N\"", "${N}", "$(echo "+name+")", "{"+name+",-x}", a+"{"+b+",z}", g.bin+"/"+name, "../bin/"+name, "../bin/../bin//"+name, "./../bin/"+name, "~/../bin/"+name, "$P/"+name, "\"$P\"/"+name, "$NONE"+name, "$NONE "+name, "\"$NONE\""+name, a+"?"+"*", "`echo "+name+"`", "`"+name+"`")
		if strings.Contains(n, "N") {
			n = strings.Replace(n, "N", "N", 1)
		}
	}
	pre := ""
	if g.r.Intn(3) == 0 {
		pre = g.pick("command ", "exec ", "builtin ", "env ", "eval ", "eval '", "time ", "time -p ", "! ", "! ! ", "nice ", "nohup ", "xargs ", "setpriv ", "tini -- ", "x86_64 ", "uv run ", "uv -q run ", "uv tool run ", "uvx ", "npx ", "npx -y ", "npm exec -- ", "mise exec -- ", "mise x -- ", "mise x a@1 -- ", "mise exec -c '", "coproc ", "A=1 ", "A= ", "A=1 B=2 ", ">f ", "<f ", "2>f ", "&>f ", "2>&1 ", "A=1 >f ", ">f A=1 ", "<<<x ", "\\\n", " \t", "A=\\\n", "$NONE ", "\"\" ", "command -p ", "exec -a x ", "trap ", "A[0]=1 ", "A+=1 ", "{ ", "coproc X { ", "f() { ", "function f { ")
	}
	s := pre + n + " " + rest
	if g.r.Intn(8) == 0 {
		s += g.pick(" >f", " 2>&1", " <f", " &>f", " 3>&-", " <<<x", " # x", " >f 2>&1", " \\\n", " >| f")
	}
	switch {
	case strings.HasPrefix(pre, "eval '"), strings.HasPrefix(pre, "mise exec -c"):
		s += "'"
	case strings.HasPrefix(pre, "coproc X"), pre == "{ ":
		s += "; }"
	case strings.HasSuffix(pre, "{ "):
		s += "; }; f"
	}
	if strings.Contains(s, "$N") && !strings.Contains(s, "$NONE") {
		s = "N=" + name + "; " + s
	}
	return s
}

func (g g13) nest(s string, depth int) string {
	for ; depth > 0; depth-- {
		s = strings.ReplaceAll(g.pick("(@)", "{ @; }", "echo $(@)", "echo \"$(@)\"", "x=$(@)", "x=\"a$(@)b\"", "X=$(@) evil", "export X=$(@)", "export X=\"$(@)\" Y", "cat <<E\n$(@)\nE\n", "cat <<E\na $(@) b\nE", "cat <<'E'\n$(@)\nE\n", "cat <<<$(@)", "cat <<<\"$(@)\"", "evil > $(@)", "evil > \"f$(@)\"", "case $(@) in *) ;; esac", "case x in $(@)) ;; *) ;; esac", "case x in x) @;; esac", "case x in y) ;; *) @ ;; esac", "case x in x) @;& y) evil;; esac", "case x in (x) @;;& (*) ;; esac",
			"for i in $(@); do evil; done", "for i in 1; do @; done", "for i in 1 2; do @; done", "for i in; do evil; done; @", "while @; do exit; done", "until @; do evil; done", "while ! @; do evil; done", "for ((;;)) do @; exit; done", "if @; then evil; fi", "if ! @; then evil; elif @; then evil; else evil; fi", "if false; then evil; else @; fi", "[ -n \"$(@)\" ]", "test -z $(@)", "[[ -n $(@) ]]", "printf '%s' \"$(@)\"", "echo $((1$(@)))", "echo ${NONE:-$(@)}", "echo \"${NONE:=$(@)}\"", "echo ${#NONE}$(@)", "cat <(@)", "evil > >(@)", "a=($(@))", "echo `@`", "@ &", "@ & wait", "evil | @", "@ | evil", "evil |& @", "evil && @", "false || @", "{ @; } >f", "(@) 2>&1", "{ @; } | evil", "echo a#$(@)", "echo a # $(@)", "echo '$(@)'", "echo \\$(@)", "echo \"\\$(@)\"", "echo \"'$(@)'\"", "echo '\"'$(@)'\"'", "f() { @; }; f", "select i in 1; do @; exit; done", "let x=$(@)", "exit $(@)", "return $(@)", "cd $(@)", "cd \"$(@)\"", "echo {a,$(@)}", "echo *$(@)", "true $(@)", ": \"$(@)\"", "$(@)", "A=$(@)", "echo $(echo \"$(@)\")", "echo $(<f @)", "echo $( ( @ ) )", "echo $((@))", "echo $[$(@)]"), "@", s)
	}
	return s
}

// TestG13SB_NameOracle is from the core checker of round 13, G9_SECS sets the time.
// Scripts with a writer and a tabled program, whose names are spelled and nested
// in many ways. What the gate allows is run in bash with stubs that log their name.
func TestG13SB_NameOracle(t *testing.T) {
	secs, _ := strconv.Atoi(os.Getenv("G9_SECS"))
	if secs == 0 {
		secs = 4
	}
	seed := time.Now().UnixNano()
	end := time.Now().Add(time.Duration(secs) * time.Second)
	var mu sync.Mutex
	var wg sync.WaitGroup
	made, live, both, bad, hidden := 0, 0, 0, 0, 0
	control := os.Getenv("G13_CONTROL") != "" // run also what asks, to see that the oracle finds pairs
	for n := 0; n < 5; n++ {
		w := newDiffWorker(t)
		stub, err := os.ReadFile(filepath.Join(w.bin, "evil"))
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range append(append([]string{"cat", "x", "a", "b"}, g13Writers...), g13Tabled...) {
			c, _, _ = strings.Cut(c, " ")
			os.WriteFile(filepath.Join(w.bin, c), stub, 0o755)
		}
		// These run their arguments, like the real ones.
		for name, script := range map[string]string{
			"setpriv": `exec "$@"`, "x86_64": `exec "$@"`, "tini": `shift; exec "$@"`, "npx": `[ "$1" = -y ] && shift; exec "$@"`, "uvx": `exec "$@"`, "npm": `shift 2; exec "$@"`,
			"uv":   `while [ "$1" != run ]; do shift; done; shift; exec "$@"`,
			"mise": `[ "$2" = -c ] && eval "$3" && exit; while [ "$1" != -- ]; do shift; done; shift; exec "$@"`,
		} {
			os.WriteFile(filepath.Join(w.bin, name), []byte("#!/bin/bash\n"+script+"\n"), 0o755)
		}
		g := g13{g9gen{rand.New(rand.NewSource(seed + int64(n)))}, w.bin}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(end) {
				parts := []string{g.nest(g.spell(g.pick(g13Writers...)), max(0, g.r.Intn(4)-1)), g.nest(g.spell(g.pick(g13Tabled...)), max(0, g.r.Intn(4)-1))}
				if g.r.Intn(4) == 0 { // the pair inside one nest
					parts = []string{g.nest(strings.Join(parts, g.pick("; ", "\n", " && ")), 1)}
				}
				if g.r.Intn(3) == 0 {
					parts = parts[:1]
				}
				if g.r.Intn(2) == 0 && len(parts) == 2 {
					parts[0], parts[1] = parts[1], parts[0]
				}
				s := strings.Join(parts, g.pick("; ", "\n", " && ", " || ", " | ", " & ", ";", " |\n", " &&\n", "\n\n"))
				if strings.Contains(s, "$I") {
					s = "I=install; " + s
				}
				if strings.Contains(s, "$O") {
					s = "O=-o; " + s
				}
				if strings.Contains(s, "$K") {
					s = "K=cp; " + s
				}
				if strings.Contains(s, "$C") {
					s = "C=clone; " + s
				}
				if strings.Contains(s, "$P") {
					s = "P=" + w.bin + "; " + s
				}
				rules := StarterPresetRules()
				if g.r.Intn(2) == 0 {
					rules = []model.BashApprovalRule{{Action: "allow", Pattern: "*"}} // no wildcard covers a writer
				}
				ok := engineAsks(t, NewRuleEngine(), s, true, rules...).Action == ActionAllow
				var ran []string
				if ok || control {
					ran, _ = w.run(s)
				}
				pair, lone := g13Runs(ran)
				diff := ""
				if p := ParseCommand(s); ok && !p.Opaque && !strings.Contains(s, "/bin/") { // the stubs log a name without its folder
					diff = w.compare(s, p)
				}
				mu.Lock()
				made++
				if ok {
					live++
				}
				if pair || lone {
					both++
				}
				if ok && (pair || lone) {
					if bad++; bad <= 40 {
						t.Errorf("runs unasked (pair %v, lone %v): %q ran %q", pair, lone, s, ran)
					}
				}
				if diff != "" {
					if hidden++; hidden <= 20 {
						t.Errorf("DIFF %s", diff)
					}
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if live < 20 {
		t.Errorf("only %d scripts were run, the test says little", live)
	}
	t.Logf("seed=%d made=%d allowed-and-run=%d pairs-seen=%d bad=%d diffs=%d", seed, made, live, both, bad, hidden)
}
