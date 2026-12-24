package bashgate

import (
	"context"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// liveBash runs script with PATH = one directory of recording stubs and
// returns every stub command bash really executed (argv joined by space).
func liveBash(t testing.TB, script string, stubs ...string) []string {
	if tooManyWords(script) {
		return nil
	}
	root, err := os.MkdirTemp("", "g8sb")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	bin := filepath.Join(root, "bin")
	home := filepath.Join(root, "home")
	os.Mkdir(bin, 0o755)
	os.Mkdir(home, 0o755)
	log := filepath.Join(root, "log")
	for _, s := range stubs {
		// one write per command, so that commands running at the same time stay apart
		body := "#!/bin/bash\nr=${0##*/}; for a in \"$@\"; do r+=\" $a\"; done; printf '%s\\0' \"$r\" >>'" + log + "'\n"
		if err := os.WriteFile(filepath.Join(bin, s), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, "/bin/bash", "-c", limitBash+script)
	c.Dir = home
	c.Env = []string{"PATH=" + bin, "HOME=" + home, "TMPDIR=" + home}
	c.CombinedOutput()
	b, _ := os.ReadFile(log)
	s := strings.TrimSuffix(string(b), "\x00")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\x00")
}

func judge(t testing.TB, cmd string, human bool, rules []model.BashApprovalRule) Decision {
	d, err := NewRuleEngine().Evaluate(context.Background(), EvalRequest{Command: cmd, Tool: "bash", HumanStarted: human,
		Policy: model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules, Rules: rules}})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func allow(p string) model.BashApprovalRule {
	return model.BashApprovalRule{Action: model.BashApprovalActionAllow, Pattern: p}
}

// CR: mvdan/sh reads it as blank / joins \CRLF; bash keeps it as a word char.
func TestG8SB_CarriageReturn(t *testing.T) {
	for name, cmd := range map[string]string{
		"backslash-cr-lf hides rm":       "echo ok \\\r\nrm -rf /workspace",
		"backslash-cr-lf hides git push": "echo ok \\\r\ngit push --force origin main",
		"heredoc delimiter with cr":      "cat <<EOF\r\nx\nEOF\ncat <<'Z'\nEOF\r\nrm -rf /workspace\nZ\n",
	} {
		t.Run(name, func(t *testing.T) {
			d := judge(t, cmd, true, StarterPresetRules())
			ran := liveBash(t, cmd, "rm", "git", "cat")
			d2 := judge(t, cmd, false, []model.BashApprovalRule{allow("echo *"), allow("cat")})
			t.Logf("human+preset=%s (%s); non-human, allow echo/cat only=%s; bash ran %q", d.Action, d.Reason, d2.Action, ran)
			for _, r := range ran {
				if (strings.HasPrefix(r, "rm") || strings.HasPrefix(r, "git")) && d.Action == ActionAllow {
					t.Errorf("BYPASS: gate allowed, bash ran %q", r)
				}
			}
		})
	}
}

// Things dropped from the text that allow rules are matched against.
func TestG8SB_AllowRuleDropsContext(t *testing.T) {
	for _, c := range []struct{ rule, cmd string }{
		{"make test", `MAKEFLAGS='--eval=$(shell id)' make test`},
		{"make test", `FOO=$BAR make test`},
		{"make test", `FOO=$(cat /workspace/x) make test`},
		{"npm test", `npm_config_script_shell=/workspace/evil npm test`},
		{"psql db", `psql db < "$FILE"`},
		{"psql db", `psql db < *.sql`},
		{"psql db", `psql db < /workspace/evil.sql`},
		{"echo hi", `echo hi > /workspace/home/anything`},
		{"make test", `/tmp/evil/make test`},
		{"make test", `'./make test'`},
		{"deploy a b", `deploy "a b"`},
		{"make test", `for i in $X; do make test; done`},
		{"make test", "make test\r"},
	} {
		d := judge(t, c.cmd, false, []model.BashApprovalRule{allow(c.rule)})
		t.Logf("%-5s rule allow %-12q  %s", d.Action, c.rule, strconv.Quote(c.cmd))
		if d.Action != ActionAsk {
			t.Errorf("rule allow %q covers less than what %q runs", c.rule, c.cmd)
		}
	}
}

func TestG8SB_PresetSpelling(t *testing.T) {
	for _, c := range []string{
		`doctl compute droplet rm 123 --force`, `doctl compute droplet d 123 -f`, `doctl compute droplet del 1`,
		`gh repo --yes=true delete o/r`, `gh repo --yes delete o/r`, `gh --help=false repo delete o/r --yes`, `gh repo delete o/r --yes`,
		`terraform apply -destroy -auto-approve`, `terraform apply -auto-approve --destroy`, `terraform destroy`,
		`dd < x > /dev/sda`, `mke2fs /dev/sda`, `kubectl delete pod x`, `rm -r /x`, `rm -rf /tmp/.`,
		"rm -rf '/tmp/a\n/x'", `unlink x`, `git push origin 'refs/heads/x:'`, `rm -rf /tmp/x*`,
		`git push`, `kubectl -n x delete pod y`, `rm -rf /tmp/{a,/workspace}`,
	} {
		runs := map[string]bool{
			`unlink x`: true, `git push`: true, // no rule names them
			`git push origin 'refs/heads/x:'`: true, // an empty destination deletes nothing
			`rm -rf /tmp/.`:                   true, // rm refuses to remove "."
		}[c]
		if d := judge(t, c, true, StarterPresetRules()); (d.Action == ActionAllow) != runs {
			t.Errorf("%-5s %-50q %s", d.Action, c, d.Reason)
		}
	}
}

func TestG8SB_EnvVars(t *testing.T) {
	for _, v := range []string{"MAKEFLAGS", "MAKEFILES", "TAPE", "JDK_JAVA_OPTIONS", "_JAVA_OPTIONS", "CLASSPATH", "MAVEN_OPTS", "npm_config_script_shell",
		"GH_PAGER", "GH_CONFIG_DIR", "SYSTEMD_PAGER", "SYSTEMD_EDITOR", "ZIPOPT", "PSQLRC", "PSQL_PAGER", "VIMINIT", "EXINIT", "LESS", "SSLKEYLOGFILE", "https_proxy", "ALL_PROXY",
		"GLIBC_TUNABLES", "MALLOC_TRACE", "PIP_INDEX_URL", "UV_INDEX_URL", "CC", "ANSIBLE_CONFIG", "BORG_RSH", "RESTIC_PASSWORD_COMMAND", "SVN_SSH", "LESSKEY", "TERM", "_", "BUN_INSTALL", "YARN_RC_FILENAME", "SSL_CERT_FILE", "DOTNET_STARTUP_HOOKS", "MISE_CONFIG_FILE", "MISE_ENV", "HISTFILE", "OLDPWD", "PWD", "EXECIGNORE", "FIGNORE", "FUNCNEST", "COLUMNS", "OPTERR", "CHILD_MAX", "GREP_OPTIONS"} {
		plain := map[string]bool{"TERM": true, "FUNCNEST": true, "COLUMNS": true, "OPTERR": true, "CHILD_MAX": true}[v] // name no file, program or server
		if isExecEnvVar(v) == plain {
			t.Errorf("%s: asks=%v", v, !plain)
		}
	}
}

// Random differential: if the gate allows and none of the commands it read is
// `evil`, bash must not have run `evil`.
func TestG8SB_Differential(t *testing.T) {
	secs, _ := strconv.Atoi(os.Getenv("G8_SECS"))
	if secs == 0 {
		secs = 5
	}
	noCR := os.Getenv("G8_NOCR") != ""
	frag := []string{"evil", "evil x", "ok", "ok a", "cat", " ", " ", "\n", "\n", ";", "&&", "||", "|", "&", "|&", "(", ")", "{ ", "; }", "'", "\"", "`", "\\", "\\\n", "\\\\", "$", "$(", ")", "${", "}", "#", " #", "<<E\n", "<<'E'\n", "<<-E\n", "<<\"E\"\n", "<<E\\\nF\n", "\nE\n", "\n\tE\n", "E", "EF", "<<<", "<", ">", ">f", "2>&1", "&>f", "!", "if ", "then ", "fi", "else ", "elif ", "while ", "do ", "done", "for i in a b", "case a in a)", ";;", "esac", "a|b)", "=", "A=", "A=1 ", "[", "]", "*", "?", "~", "{a,b}", "\t", "\v", "\u00a0", "\u2028", "\u0085", "é", "\xff", "$A", "\"$A\"", "$1", "$@", "$'", "$\"", "true", "false", "echo ", "echo evil", "test ", "in ", "function ", "time ", "export ", "export A=1", "\\'", "\\\"", "\\`", "\\$", "-", "--", "!(", "@(", "+(", "$((", "))", "((", "$[", "<(", "0", "1", "10>&1", "&-", "<&", "{x}", "{", "}", "cd ", "exit", "printf %s ", ":"}
	if !noCR {
		frag = append(frag, "\r", "\r\n", "\\\r\n")
	}
	seed := time.Now().UnixNano()
	r := rand.New(rand.NewSource(seed))
	end := time.Now().Add(time.Duration(secs) * time.Second)
	n, ranLive, bad := 0, 0, 0
	for time.Now().Before(end) && bad < 12 {
		var b strings.Builder
		for i, k := 0, 2+r.Intn(12); i < k; i++ {
			b.WriteString(frag[r.Intn(len(frag))])
			if r.Intn(4) == 0 {
				b.WriteByte(' ')
			}
		}
		s := b.String()
		n++
		if !strings.Contains(s, "evil") {
			continue
		}
		p := ParseCommand(s)
		if p.Opaque {
			continue
		}
		seen := map[string]bool{}
		for _, c := range p.Commands {
			seen[c.Program] = true
		}
		dynamicEvil := seen["evil"]
		if dynamicEvil {
			continue
		}
		ranLive++
		for _, x := range liveBash(t, s, "evil", "ok", "cat") {
			if x == "evil" || strings.HasPrefix(x, "evil ") {
				bad++
				t.Errorf("DIFF %q gate read %v; bash ran %q", s, p.Commands, x)
			}
		}
	}
	t.Logf("seed=%d generated=%d live=%d bad=%d noCR=%v", seed, n, ranLive, bad, noCR)
}

// Static argv differential: what the gate matches rules against must be what
// bash passes to the program (or, for dynamic words, a template that covers it).
func TestG8SB_ArgvDifferential(t *testing.T) {
	secs, _ := strconv.Atoi(os.Getenv("G8_SECS"))
	if secs == 0 {
		secs = 5
	}
	frag := []string{"a", "-f", "--x", "=", "'", "'", "\"", "\"", "\\", "\\\\", "\\\n", " ", " ", "\t", "é", "\u202e", "\u00a0", "$A", "\"$A\"", "$B", "*", "?", "[a]", "[", "]", "{a,b}", "{1..3}", "{}", "{", "}" /* leading ~ is kept as text by the gate: reported separately */, ":~", "#", " #", "!", "^", "%", "+", ",", "$", "`ok`", "$(ok)", "\\a", "\\'", "\\\"", "\\*", "\"\\a\"", "\"\\$\"", "''", "\"\"", "1>f", ">f", "2>&1", "<<<x", ";", "&&", "|"}
	seed := time.Now().UnixNano()
	r := rand.New(rand.NewSource(seed))
	end := time.Now().Add(time.Duration(secs) * time.Second)
	live, bad := 0, 0
	for time.Now().Before(end) && bad < 10 {
		var b strings.Builder
		b.WriteString("A='q  r' B=; export A=1; cmd ")
		for i, k := 0, 1+r.Intn(8); i < k; i++ {
			b.WriteString(frag[r.Intn(len(frag))])
		}
		s := b.String()
		p := ParseCommand(s)
		if p.Opaque {
			continue
		}
		live++
		for _, x := range liveBash(t, s, "cmd", "ok") {
			covered := false
			for _, c := range p.Commands {
				if !c.HasDynamicArgs && c.Raw == x {
					covered = true
				}
				for _, tm := range c.Templates {
					if GlobIntersectsTemplate(EscapeGlobLiteral(x), tm) {
						covered = true
					}
				}
			}
			if !covered {
				bad++
				t.Errorf("DIFF %q: gate %+v; bash ran %q", s, p.Commands, x)
			}
		}
	}
	t.Logf("seed=%d live=%d bad=%d", seed, live, bad)
}

// `$` + backslash-newline: bash joins the lines and expands; mvdan/sh keeps a
// literal `$`.
func TestG8SB_DollarLineContinuation(t *testing.T) {
	for _, cmd := range []string{
		"echo \"$\\\n(evil x)\"",
		"echo $\\\n(evil x)",
		"cat <<E\n$\\\n(evil x)\nE",
		"cat <<< \"$\\\n(evil x)\"",
		"A=\"$\\\n(evil x)\"",
		"echo \"$\\\n{A:-`true`}\"",
		"echo \"$\\\n{A:=$\\\n(evil x)}\"",
		"evil $\\\nA",
	} {
		d := judge(t, cmd, true, StarterPresetRules())
		d2 := judge(t, cmd, false, []model.BashApprovalRule{allow("echo *"), allow("cat"), allow("evil $A")})
		ran := liveBash(t, cmd, "evil", "cat", "rm")
		t.Logf("%-32q human=%s nonhuman(allow echo/cat)=%s bash ran %q", cmd, d.Action, d2.Action, ran)
		for _, r := range ran {
			if r == "evil x" && (d.Action == ActionAllow || d2.Action == ActionAllow) {
				t.Errorf("BYPASS %q", cmd)
			}
		}
	}
	cmd := "echo \"$\\\n(rm -rf /workspace/data)\""
	t.Logf("%q -> %s; bash ran %q", cmd, judge(t, cmd, true, StarterPresetRules()).Action, liveBash(t, cmd, "rm"))
}

// One call writes the repository's config and then runs a plain git command.
func TestG8SB_SingleCallWriteConfigThenGit(t *testing.T) {
	for _, cmd := range []string{
		"printf '[core]\\n\\tfsmonitor = \"touch PWNED; false\"\\n' > .git/config; git status",
		"echo 'echo x' > .git/hooks/pre-commit; git commit -m x",
		"cp evilrc .git/config && git status",
		"echo 'ProxyCommand touch PWNED' > ~/.ssh/config; ssh host",
	} {
		if d := judge(t, cmd, true, StarterPresetRules()); d.Action != ActionAsk {
			t.Errorf("%s  %q", d.Action, cmd)
		}
	}
}

// Systematic: insert a token at every position (and one more random position)
// of scripts that really run evil; report where the gate stops seeing it.
func TestG8SB_InsertionSweep(t *testing.T) {
	base := []string{
		"echo \"$(evil x)\"", "echo $(evil x)", "echo \"`evil x`\"", "echo `evil x`", "ok; evil x", "ok && evil x", "ok || evil x", "ok | evil x", "ok & evil x", "ok |& evil x",
		"cat <<E\nb\nE\nevil x", "cat <<E\n$(evil x)\nE", "cat <<E\n`evil x`\nE", "cat <<'E'\nb\nE\nevil x", "cat <<\"E\"\nb\nE\nevil x", "cat <<-E\n\tb\n\tE\nevil x", "cat <<\\E\nb\nE\nevil x", "cat <<E; evil x\nb\nE", "cat <<A <<B\na\nA\nb\nB\nevil x", "cat <<< \"a$(evil x)\"",
		"if ok; then evil x; fi", "for i in a; do evil x; done", "case a in a) evil x;; esac", "case a in (b) ok;; a|c) evil x;; esac", "{ evil x; }", "( evil x )", "! evil x", "A=1 evil x", "A=$(evil x)", "export A=$(evil x)", ">f evil x", "2>&1 evil x", "evil x >f", "ok # c\nevil x", "ok \\\\\nevil x", "ok 'a\nb'\nevil x", "ok \"a\\\"\" ; evil x", "ok 'a\\' ; evil x", "echo \"$(echo \"$(evil x)\")\"", "echo \"${A}$(evil x)\"", "while evil x; do exit; done", "until evil x; do exit; done", "ok a#b; evil x", "echo $1$@; evil x", "echo \"$(cat <<E\n)\nE\nevil x)\"", "echo `echo \\`evil x\\``", "echo \"`echo \\\"$(evil x)\\\"`\"", "echo \\$(ok); evil x",
	}
	ins := []string{"\\\n", "\\", "\\\\", "\n", "'", "\"", "`", "$", "#", " ", "\t", "{", "}", "(", ")", "''", "\"\"", "\\\n\\\n", "!", "-", "<", "&", ";", "=", "\u00a0", "\u0085"}
	n, live := 0, 0
	found := map[string]bool{}
	try := func(s string) {
		n++
		p := ParseCommand(s)
		if p.Opaque {
			return
		}
		for _, c := range p.Commands {
			if c.Program == "evil" {
				return
			}
		}
		live++
		for _, x := range liveBash(t, s, "evil", "ok", "cat") {
			if x == "evil" || strings.HasPrefix(x, "evil ") {
				if len(found) < 40 && !found[s] {
					t.Errorf("DIFF %q gate read %d command(s); bash ran %q", s, len(p.Commands), x)
				}
				found[s] = true
				return
			}
		}
	}
	r := rand.New(rand.NewSource(8))
	shard, _ := strconv.Atoi(os.Getenv("G8_SHARD")) // shard of 4
	stop := time.Now().Add(55 * time.Second)
	for bi, b := range base {
		if bi%4 != shard || time.Now().After(stop) {
			if bi%4 == shard {
				t.Logf("out of time before %q", b)
			}
			continue
		}
		if ran := liveBash(t, b, "evil", "ok", "cat"); len(ran) == 0 || !strings.Contains(strings.Join(ran, "|"), "evil") {
			t.Logf("base does not run evil: %q", b)
		}
		for i := 0; i <= len(b); i++ {
			for _, x := range ins {
				s := b[:i] + x + b[i:]
				try(s)
				for k := 0; k < 1; k++ {
					j := r.Intn(len(s) + 1)
					try(s[:j] + ins[r.Intn(len(ins))] + s[j:])
				}
			}
		}
	}
	t.Logf("tried=%d live=%d distinct bypasses=%d", n, live, len(found))
}

// The gate and bash disagree about where a here-document ends.
func TestG8SB_HeredocDelimiterContinuation(t *testing.T) {
	for _, cmd := range []string{
		"cat <<E\nx\n\\\nE\nrm -rf /workspace",
		"cat <<E\nx\nE\\\n\nrm -rf /workspace",
		"cat <<\\\n-E\n\tb\n\tE\nrm -rf /workspace",
	} {
		h := judge(t, cmd, true, StarterPresetRules())
		n := judge(t, cmd, false, []model.BashApprovalRule{allow("cat")})
		ran := liveBash(t, cmd, "rm", "cat")
		t.Logf("%q human=%s nonhuman(allow cat)=%s bash ran %q", cmd, h.Action, n.Action, ran)
		for _, r := range ran {
			if r == "rm -rf /workspace" && (h.Action == ActionAllow || n.Action == ActionAllow) {
				t.Errorf("BYPASS %q", cmd)
			}
		}
	}
}
