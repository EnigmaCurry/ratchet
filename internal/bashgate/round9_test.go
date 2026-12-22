package bashgate

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestValuesThatCanVanish covers every place where one word of the script may
// reach the program as no word or as an empty string, which moves the words
// after it. `rest` holds an option that must not get past the check.
func TestValuesThatCanVanish(t *testing.T) {
	checkGateCases(t, []gateCase{
		// glued to a short option: bare option when empty, takes the next word
		{`tar -c -f"$E" -- -Icmd a`, ActionAsk},
		{`tar -c -f"$E" -C "$Y" a`, ActionAsk},
		{`tar -czf"$E" -- -Icmd a`, ActionAsk},
		{`tar -xf a.tar -C"$E" -- --to-command=cmd`, ActionAsk},
		{`tar -c -f"${E}" a`, ActionAsk},
		{`tar -c -f"$(echo)" a`, ActionAsk},
		{"tar -c -f\"`echo`\" a", ActionAsk},
		{`tar -c -f""$E a`, ActionAsk},
		{`tar -c -f"""$E" a`, ActionAsk},
		{`tar -c -f''"$E" a`, ActionAsk},
		{`tar -c "-f$E" a`, ActionAsk},
		{`tar -c -"f$E" a`, ActionAsk},
		{`tar -c \-f"$E" a`, ActionAsk},
		{`tar -c -f"$E"$F a`, ActionAsk},
		{`tar -c -f"$E"x a`, ActionAsk}, // only a fixed start counts
		{`tar czf"$E" -Icmd a`, ActionAsk},
		{`curl -s -d"$E" -o "$Y" https://h/`, ActionAsk},
		{`curl -sd"$E" -- "$Y" https://h/`, ActionAsk},
		{`curl -X"$E" https://h/`, ActionAsk},
		{`curl -H"$E" https://h/`, ActionAsk},
		{`curl -o"$E" https://h/`, ActionAsk},
		{`wget -P"$E" -O "$Y" https://h/`, ActionAsk},
		{`wget -O"$E" https://h/`, ActionAsk},
		{`ssh -p"$E" host ls`, ActionAsk},
		{`git log -S"$E" --grep "$Y"`, ActionAsk},
		{`git log -n"$E" -- x`, ActionAsk},
		{`git grep -e"$E" -- -Ocmd -e a`, ActionAsk},
		{`git commit -m"$E" -m "$Y"`, ActionAsk},
		{`git commit -am"$E"`, ActionAsk},
		{`git stash push -m"$E"`, ActionAsk},
		{`git blame -L"$E" f`, ActionAsk},
		{`git checkout -b"$E" x`, ActionAsk},
		{`git switch -c"$E" x`, ActionAsk},
		// optional values: never take the next word, but held to the same rule
		{`git diff -U"$E"`, ActionAsk},
		{`git diff -M"$E"`, ActionAsk},
		{`git tag -l -n"$E"`, ActionAsk},
		// a fixed first character proves that the value is there
		{`tar -c -f"o$E" -- a`, ActionAllow},
		{`tar -c -fo"$E" -- a`, ActionAllow},
		{`tar -czf"./$E" dir`, ActionAllow},
		{`git commit -m"fix: $E"`, ActionAllow},
		{`curl -H"X-A: $E" https://h/`, ActionAllow},
		// `--opt=` keeps an empty value (TestEmptyValuesKeepTheirPlace)
		{`tar -c --file="$E" a`, ActionAllow},
		{`rsync -a --exclude="$E" a b`, ActionAllow},
		{`git log --grep="$E"`, ActionAllow},
		{`git log --format="$E"`, ActionAllow},
		{`git diff --stat="$E"`, ActionAllow},
		{`tar -c --file=$E a`, ActionAsk},
		{`tar -c --file="$@" a`, ActionAsk},
		// a separate quoted value is always exactly one word
		{`tar -c -f "$E" a`, ActionAllow},
		{`git commit -m "$E"`, ActionAllow},
		{`git commit -m ""`, ActionAllow},
		{`curl -d "$E" https://h/`, ActionAllow},
		// a separate value that can be no word, or several
		{`tar -c -f $E a`, ActionAsk},
		{`tar -c -f "$@" a`, ActionAsk},
		{`tar -c -f "$*" a`, ActionAsk},
		{`tar -c -f "${A[@]}" a`, ActionAsk},
		{`tar -c -f "${A[*]}" a`, ActionAsk},
		{`tar -c -f "${E:-x}" a`, ActionAsk},
		{`tar -c -f "${E+$@}" a`, ActionAsk},
		{`tar -c -f "${@:1}" a`, ActionAsk},
		{`tar -c -f "${!E@}" a`, ActionAsk},
		{`tar -c -f $(echo) a`, ActionAsk},
		{`tar -c -f ""$E a`, ActionAsk},
		{`tar -c -f {,x} a`, ActionAsk},
		{`tar -c -f * a`, ActionAsk},
		{`tar cf $E a`, ActionAsk},
		{`tar cf "$@" a`, ActionAsk},
		{`tar cf "$E" a`, ActionAllow},
		// bare words that can vanish
		{`git diff $E --output=x`, ActionAsk},
		{`git log "$@"`, ActionAsk},
		{`git stash push $E`, ActionAsk},
		{`git remote show $E`, ActionAsk},
		{`git $E status`, ActionAsk},
		{`git -C "$E" status`, ActionAsk},
		{`git -C $E status`, ActionAsk},
		{`kubectl -n "$E" get pods`, ActionAsk},
		{`terraform -chdir="$E" plan`, ActionAsk},
		{`find . -name $E -print`, ActionAsk},
		{`sed -e "$E" f`, ActionAsk},
	})
}

// TestEmptyValuesKeepTheirPlace proves against the installed programs that
// `-x ""` and `--opt=` leave the next word to be read as an option, which is
// what makes `-f "$E"` and `--file="$E"` readable.
func TestEmptyValuesKeepTheirPlace(t *testing.T) {
	root := t.TempDir()
	repo := newProbeRepo(t, root)
	probed := map[string]int{}
	for _, tab := range allOptionTables() {
		probe, ok := arityProbes[tab.prog]
		if !ok || tab.prog == "sed" || tab.prog == "find" || len(tab.prefix) == 1 && strings.HasPrefix(tab.prefix[0], "(") {
			continue // sed, find and options before a subcommand have to be static
		}
		if _, err := exec.LookPath(tab.prog); err != nil {
			t.Logf("%s is not installed, not probed", tab.prog)
			continue
		}
		for _, r := range tab.spec.rules {
			for _, opt := range strings.Fields(r.names) {
				var forms [][]string
				if r.arity == argRequired {
					forms = append(forms, []string{opt, ""})
				}
				if r.arity != argNone && strings.HasPrefix(opt, "--") {
					forms = append(forms, []string{opt + "="})
				}
				if tab.name() == "git rev-parse" {
					continue // echoes unknown words; has no option that takes a value
				}
				for _, form := range forms {
					argv := append(append([]string(nil), tab.prefix...), form...)
					out := runIsolated(t, root, repo, tab.prog, append(argv, probe.word)...)
					probed[tab.prog]++
					// Refusing the empty value itself is just as good: nothing runs.
					refused := regexp.MustCompile(`(?i)(error|fatal|unknown|invalid|missing|bad|not|expects|option)`).MatchString(out)
					if !probe.rejected.MatchString(out) {
						t.Logf("%s %q: next word not reported: %q", tab.prog, argv, out)
						if !refused {
							t.Errorf("%s %q took the next word as its value", tab.prog, argv)
						}
					}
				}
			}
		}
	}
	t.Logf("empty values probed per program: %v", probed)
}

// TestRepositoryAndHostOperands: programs that hand operands on to another
// program must not get one that reads as an option there, even after `--`.
func TestRepositoryAndHostOperands(t *testing.T) {
	for _, sub := range []string{"pull", "push", "fetch", "clone", "ls-remote", "remote show", "remote get-url"} {
		for _, operands := range []string{
			`-- '--upload-pack=cmd; git-upload-pack' ../up`,
			`-- ../up '--upload-pack=cmd; git-upload-pack'`,
			`-- origin main --upload-pack=cmd`,
			`-- "--upload-pack=$X"`,
			`-- "$X"`,
			`-- "$X" ../up`,
			`-- ../up "$X"`,
			`-- $X`,
			`-- "$@"`,
			`-- origin/$X`,
			`-- {-u,x}`,
			`-- *`,
			`-- ../up *`,
			`-- [-]*`,
			`*`,
			`-- -`,
			`-`,
			`-- \--upload-pack=cmd`,
			`-- ""--upload-pack=cmd`,
			`--upload-pack=cmd ../up`,
			`--upload-pack cmd ../up`,
			`--upload-pack="$X" ../up`,
			`--upload-pa=cmd ../up`,
			`--receive-pack=cmd ../up`,
			`--receive-pack cmd ../up`,
			`--exec=cmd ../up`,
			`--exec cmd ../up`,
			`--exe=cmd ../up`,
			`-u cmd --exec=x ../up`,
			`../up --exec=cmd`,
			`ext::'sh -c cmd'`,
			`-- 'ext::sh -c cmd'`,
			`"ext::sh -c $X"`,
			`EXT::x`,
			`e"xt::"x`,
			`ext:://x`,
			`ext://x`,
			`fd::3`,
			`fd::3,4/x`,
			`fd://3`,
			`foo.bar+x-1::y`,
			`"e$X"`,
			`"ext:$X"`,
			`"https$X"`,
			`"https:$X"`,
			`"https:/$X"`,
			`ext*`,
		} {
			cmd := "git " + sub + " " + operands
			if dec := evalHuman(t, noRulesPolicy(), cmd); dec.Action != ActionAsk || !dec.Opaque {
				t.Errorf("%q ran without asking", cmd)
			}
		}
	}
	for _, prog := range []string{"scp", "sftp", "rsync"} {
		for _, operands := range []string{
			`-- -oProxyCommand=cmd h:x`,
			`-- a '-oProxyCommand=cmd:x'`,
			`-- a --rsh=cmd h:x`,
			`-- "$X" h:x`,
			`-- a "$X"`,
			`-- $X`,
			`-- "$@"`,
			`-- {-S,x} h:x`,
			`a -- -oProxyCommand=cmd`,
			`-e cmd a h:x`,
			`--rsh=cmd a h:x`,
			`--rsync-path=cmd a h:x`,
			`-S cmd a h:x`,
			`-Dcmd a h:x`,
			`-`,
		} {
			cmd := prog + " " + operands
			if dec := evalHuman(t, noRulesPolicy(), cmd); dec.Action != ActionAsk || !dec.Opaque {
				t.Errorf("%q ran without asking", cmd)
			}
		}
	}
	checkGateCases(t, []gateCase{
		{`git pull`, ActionAllow},
		{`git pull --rebase origin main`, ActionAllow},
		{`git pull -- origin main`, ActionAllow},
		{`git pull origin "feature/$B"`, ActionAllow},
		{`git fetch origin "v$V"`, ActionAllow},
		{`git push origin HEAD:refs/heads/x`, ActionAllow},
		{`git fetch origin main`, ActionAllow},
		{`git fetch ../up`, ActionAllow},
		{`git clone https://h/r.git dir`, ActionAllow},
		{`git clone "https://$HOST/r.git" "./$DIR"`, ActionAllow},
		{`git clone git@h:me/r.git`, ActionAllow},
		{`git clone h:me/r.git`, ActionAllow},
		{`git clone ssh://git@h/r`, ActionAllow},
		{`git clone file:///srv/r`, ActionAllow},
		{`git clone ./a::b`, ActionAllow},
		{`git ls-remote --heads origin`, ActionAllow},
		{`git remote show origin`, ActionAllow},
		{`git remote get-url origin`, ActionAllow},
		{`rsync -a -- ./a h:x`, ActionAllow},
		{`rsync -a "./$A" h:x`, ActionAllow},
		{`rsync -a ./* h:x`, ActionAllow},
		{`scp -- ./a h:x`, ActionAllow},
		// ssh: host and first word after it, `--` before the host does not help
		{`ssh -- -oProxyCommand=cmd h`, ActionAsk},
		{`ssh -- h -oProxyCommand=cmd`, ActionAsk},
		{`ssh -p 9 -- h '-oProxyCommand=cmd'`, ActionAsk},
		{`ssh -- "$H" ls`, ActionAsk},
		{`ssh -- h "$X"`, ActionAsk},
		{`ssh h -oProxyCommand=cmd`, ActionAsk},
		{`ssh h "$X"`, ActionAsk},
		{`ssh - ls`, ActionAsk},
		{`ssh -- h ls -la`, ActionAllow},
		{`ssh h ls -la "$X"`, ActionAllow},
		{`ssh h -- "$X"`, ActionAllow}, // ssh reads no options after HOST --
	})
}

// TestGitHandsNoDashWordOn runs every readable git form with an option-like
// word after `--` and looks at the git processes it starts: the word must not
// reach one of them in front of a `--`. git pull is the control.
func TestGitHandsNoDashWordOn(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	const word = "--ratchet-handed-on=x"
	handedOn := func(argv ...string) []string {
		root := t.TempDir()
		repo := newProbeRepo(t, root)
		runIsolated(t, root, repo, "git", "clone", "-q", ".", "../up")
		// Match the word itself as a pathspec, so that no command stops early.
		if err := os.WriteFile(filepath.Join(repo, word), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd, done := isolatedCommand(t, root, repo, "git", argv...)
		defer done()
		cmd.Env = append(cmd.Env, "GIT_TRACE=1")
		out, _ := cmd.CombinedOutput()
		var bad []string
		for _, line := range strings.Split(string(out), "\n") {
			_, child, ok := strings.Cut(line, "trace: run_command: ")
			at := strings.Index(child, word)
			if ok && at >= 0 && !strings.Contains(child[:at], " -- ") {
				bad = append(bad, child)
			}
		}
		return bad
	}
	if len(handedOn("pull", "--", "../up", word)) == 0 {
		t.Error("test is blind: git pull is known to hand its operands to git fetch without --")
	}
	for _, tab := range allOptionTables() {
		if tab.prog != "git" || strings.HasPrefix(tab.prefix[0], "(") || tab.spec.strictOperands || tab.spec.noOperands {
			continue
		}
		forms := [][]string{{"--", word}, {"--", "a.txt", word}}
		for _, r := range tab.spec.rules {
			for _, opt := range strings.Fields(r.names) {
				if r.arity == argRequired {
					forms = append(forms, []string{opt, "1", "--", word})
				} else {
					forms = append(forms, []string{opt, "--", word})
				}
			}
		}
		for _, f := range forms {
			for _, child := range handedOn(append(append([]string(nil), tab.prefix...), f...)...) {
				t.Errorf("%s %q starts %s", tab.name(), f, child)
			}
		}
	}
}

// TestSSHOptionsAfterDashDash asks the installed ssh (-G prints the settings
// and exits without connecting) how it reads option-like words after `--`.
func TestSSHOptionsAfterDashDash(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("ssh is not installed")
	}
	root := t.TempDir()
	const opt = "-oProxyCommand=ratchet-probe"
	run := func(argv ...string) string {
		return runIsolated(t, root, root, "ssh", append([]string{"-F", "none", "-G"}, argv...)...)
	}
	if !strings.Contains(run("127.0.0.1", opt), "proxycommand ratchet-probe") {
		t.Fatal("test is blind: ssh reads options after the host")
	}
	for _, argv := range [][]string{{"--", "127.0.0.1", opt}, {"127.0.0.1", "--", opt}, {"--", opt, "127.0.0.1"}} {
		t.Logf("%q read as an option: %v", argv, strings.Contains(run(argv...), "proxycommand ratchet-probe"))
	}
	if strings.Contains(run("127.0.0.1", "--", opt), "proxycommand ratchet-probe") {
		t.Error("ssh HOST -- WORD reads WORD as an option, but the gate allows any word there")
	}
}
