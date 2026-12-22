package bashgate

// Round-7 checker fuzzers, adopted.

import (
	"context"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// FuzzR7UnifiedAllowListAndGlobInvariants fuzzes the Round-7 unified
// checkOptionAllowList (3-class arity, single-word option values, ssh
// stopAfterPos=2, tar legacyFirst, git log -N, -- handling) and the aligned
// multi-long-option ASK matcher (MatchGlobForAsk vs GlobIntersectsTemplateForAsk).
func FuzzR7UnifiedAllowListAndGlobInvariants(f *testing.F) {
	seeds := []struct {
		pat, prog, sub, a1, a2, val string
	}{
		{"prog --alpha * --beta *", "prog", "--a", "--b", "arg", "x"},
		{"prog --foo * --bar * --baz", "prog", "--f=1", "--b=2", "--ba", "y"},
		{"rm *--force*", "rm", "--fo", "/workspace", "", "z"},
		{"git push * -f *", "git", "push", "-uf", "origin", "main"},
		{"git ls-remote *", "git", "ls-remote", "--sort=ref", "/tmp/r", "--upload-pack=id"},
		{"git diff *", "git", "diff", "-U3", "--function-context", "--ext-diff"},
		{"git log *", "git", "log", "-10", "--pretty=oneline", "--output=x"},
		{"git show *", "git", "show", "-M50%", "--unified=3", "--output=x"},
		{"git switch *", "git", "switch", "-c", "feat", "--unlisted"},
		{"git commit *", "git", "commit", "-Sm", "msg", "--unlisted"},
		{"git blame *", "git", "blame", "-M10", "--abbrev=7", "a.txt"},
		{"git config *", "git", "config", "--get", "user.name", "extra"},
		{"git worktree *", "git", "worktree", "list", "--porcelain", "add"},
		{"ssh *", "ssh", "127.0.0.1", "-p", "22", "-F"},
		{"tar *", "tar", "czf", "a.tgz", "src/a", "--checkpoint=1"},
		{"rsync *", "rsync", "-avz", "--exclude=a", "src/", "dst/"},
		{"curl *", "curl", "-sSL", "-H", "A: B", "https://example.com"},
		{"wget *", "wget", "-q", "-O", "/tmp/x", "https://example.com"},
		{"scp *", "scp", "-r", "a", "b", "-S"},
		{"sftp *", "sftp", "-v", "host", "", "-D"},
		{"kubectl delete*", "kubectl", "-n", "prod", "delete", "pod"},
		{"doctl * delete*", "doctl", "-o", "json", "apps", "delete"},
	}
	for _, s := range seeds {
		f.Add(s.pat, s.prog, s.sub, s.a1, s.a2, s.val)
	}

	eng := NewRuleEngine()
	starterPol := StarterPresetPolicy()
	emptyPol := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules}
	allPol := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeAll}

	f.Fuzz(func(t *testing.T, pat, prog, sub, a1, a2, val string) {
		if len(pat) > 128 || len(prog) > 24 || len(sub) > 32 || len(a1) > 48 || len(a2) > 48 || len(val) > 48 {
			return
		}
		cmd := strings.TrimSpace(strings.Join([]string{prog, sub, a1, a2}, " "))

		// 1. Monotonicity: MatchGlob => MatchGlobForAsk.
		if MatchGlob(pat, cmd) && !MatchGlobForAsk(pat, cmd) {
			t.Fatalf("MatchGlob(%q, %q)=true but MatchGlobForAsk=false", pat, cmd)
		}

		// 2. Multi-long-option static/dynamic ASK agreement:
		// If a quoted dynamic command instantiates to a concrete static command
		// matching MatchGlobForAsk(pat, concrete), then GlobIntersectsTemplateForAsk
		// MUST return true on at least one template.
		if isSimpleTok(prog) && isSafeVal(sub) && isSafeVal(a1) && isSafeVal(val) {
			dyn := prog + ` ` + sub + ` ` + a1 + ` "$X"`
			conc := prog + ` ` + sub + ` ` + a1 + ` "` + val + `"`
			pDyn := ParseCommand(dyn)
			pConc := ParseCommand(conc)
			if !pDyn.Opaque && !pConc.Opaque && len(pDyn.Commands) == 1 && len(pConc.Commands) == 1 {
				cDyn := pDyn.Commands[0]
				cConc := pConc.Commands[0]
				if cDyn.HasDynamicArgs && !cConc.HasDynamicArgs && MatchGlobForAsk(pat, cConc.Raw) {
					hit := false
					for _, tmpl := range cDyn.Templates {
						if GlobIntersectsTemplateForAsk(pat, tmpl) {
							hit = true
							break
						}
					}
					if !hit {
						t.Fatalf("ASK TEMPLATE SOUNDNESS VIOLATION: pat=%q dyn=%q conc=%q val=%q", pat, dyn, conc, val)
					}
				}
			}
		}

		// 3. No unlisted option smuggling via unquoted/brace/$@ in option values for allow-listed progs.
		if prog == "git" && isSimpleTok(sub) && isSafeVal(a1) {
			for _, badVal := range []string{`$X`, `$(echo x)`, `{a,--upload-pack=id}`, `"$@"`} {
				badCmd := prog + ` ` + sub + ` ` + a1 + ` ` + badVal
				dec, err := eng.Evaluate(context.Background(), EvalRequest{
					Policy:       emptyPol,
					Command:      badCmd,
					HumanStarted: true,
				})
				if err != nil {
					t.Fatalf("Evaluate error: %v", err)
				}
				if dec.Action != ActionAsk && !strings.HasPrefix(a1, "--") && a1 != "--" {
					// If a1 wasn't `--`, an unquoted/brace/$@ token before `--` on an allow-listed git subcmd must ask!
					if _, listed := gitSubcommandAllowLists[sub]; listed && a1 != "--" {
						t.Fatalf("UNQUOTED/MULTI-WORD BEFORE -- ALLOWED on git %s: cmd=%q reason=%q", sub, badCmd, dec.Reason)
					}
				}
			}
		}

		// 4. Non-human turn with empty rules NEVER allows non-empty command.
		if cmd != "" {
			decNH, err := eng.Evaluate(context.Background(), EvalRequest{
				Policy:       emptyPol,
				Command:      cmd,
				HumanStarted: false,
			})
			if err != nil {
				t.Fatalf("Evaluate error: %v", err)
			}
			if decNH.Action != ActionAsk {
				t.Fatalf("NON-HUMAN UNMATCHED ALLOWED: cmd=%q reason=%q", cmd, decNH.Reason)
			}
		}

		// 5. Mode all NEVER allows.
		decAll, err := eng.Evaluate(context.Background(), EvalRequest{
			Policy:       allPol,
			Command:      cmd,
			HumanStarted: true,
		})
		if err != nil {
			t.Fatalf("Evaluate mode=all error: %v", err)
		}
		if decAll.Action != ActionAsk {
			t.Fatalf("MODE ALL ALLOWED: cmd=%q", cmd)
		}

		// 6. Smoke-test StarterPreset (no panics/hangs).
		_, _ = eng.Evaluate(context.Background(), EvalRequest{
			Policy:       starterPol,
			Command:      cmd,
			HumanStarted: true,
		})
	})
}

func isSimpleTok(s string) bool {
	if s == "" || len(s) > 16 || s[0] == '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func isSafeVal(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == 0x7f || strings.ContainsRune(`"\$`+"`"+`';|&<>() *?[]{}#~!`, rune(c)) {
			return false
		}
	}
	return true
}

// FuzzR7AllowListAndOptionArity exercises fresh Round-7 seeds (three-class arity,
// ssh post-host, tar legacyFirst, git sub-subcommands, glob operands, ask/template
// parity, and allow-never-matches-dynamic invariants).
func FuzzR7AllowListAndOptionArity(f *testing.F) {
	seeds := []string{
		`git config core.fsmonitor 'rm -rf v' --help && git status`,
		`git config --local --list`,
		`git config --get user.name`,
		`git stash list -m --output=pwned.txt`,
		`git stash show -m --ext-diff`,
		`git stash push -m "$MSG"`,
		`git worktree list`,
		`git worktree lock --reason "busy" /tmp/wt`,
		`git worktree --reason list add /tmp/wt`,
		`git diff --function-context --output=pwned.txt`,
		`git diff -U3 a.txt`,
		`git diff -U --output=pwned.txt`,
		`git log -10 --oneline`,
		`git switch -c feat/test`,
		`git ls-remote [-]* repo`,
		`git diff *`,
		`git diff src/*`,
		`git add -- *.go`,
		`ssh 127.0.0.1 -p 2222 uname`,
		`ssh 127.0.0.1 -F /tmp/cfg`,
		`ssh 127.0.0.1 -o "proxycommand=id"`,
		`ssh "" 127.0.0.1 -F /tmp/cfg`,
		`ssh - 127.0.0.1 -F /tmp/cfg`,
		`ssh "$HOST" uname`,
		`tar czf out.tar src/`,
		`tar cfC out.tar /tmp a.txt`,
		`tar -cf /dev/null [-]* f.txt`,
		`tar -cf /dev/null *.txt`,
		`rsync -avz src/ dst/`,
		`rsync [-]* localhost:dst`,
		`curl -s -w '%output{>>.git/config}x' http://127.0.0.1:1/`,
		`curl -sSL -H "Accept: application/json" "https://$HOST/api"`,
		`curl --next https://example.com`,
		`curl -c /tmp/jar https://example.com`,
		`curl -D /tmp/hdr https://example.com`,
		`wget -q -O out.txt http://127.0.0.1:1/x`,
		`wget [-]* http://127.0.0.1:1/x`,
		`scp -P 2222 a.txt 127.0.0.1:/tmp/`,
		`sftp -P 2222 127.0.0.1`,
		`kubectl --kubeconfig=/tmp/k get pods`,
		`kubectl -n default delete pod x`,
		`doctl -c /tmp/d account get`,
		`terraform -chdir=/tmp/t destroy`,
		`git commit --message="a"$B`,
		`git commit -m"$MSG"`,
		`rm -rf /tmp/foo`,
		`rm -rf /tmp/foo/`,
		`rm -rf /tmp//foo`,
		`rm -rf /tmp/"$X"`,
		`git push -uf origin main`,
		`git push --force-with-lease origin main`,
		`git push origin :branch`,
		`git push origin +main`,
	}
	for _, s := range seeds {
		f.Add(s)
	}

	eng := NewRuleEngine()
	starter := model.PodBashApprovalPolicy{
		Mode:  model.BashApprovalModeRules,
		Rules: StarterPresetRules(),
	}
	allowOnly := model.PodBashApprovalPolicy{
		Mode: model.BashApprovalModeRules,
		Rules: []model.BashApprovalRule{
			{Action: model.BashApprovalActionAllow, Pattern: "*"},
		},
	}
	modeAll := model.PodBashApprovalPolicy{
		Mode: model.BashApprovalModeAll,
	}

	f.Fuzz(func(t *testing.T, cmd string) {
		if len(cmd) > 2048 {
			cmd = cmd[:2048]
		}
		// 1. Mode all ALWAYS asks.
		decAll, err := eng.Evaluate(context.Background(), EvalRequest{
			Policy:       modeAll,
			Command:      cmd,
			HumanStarted: true,
		})
		if err != nil {
			t.Fatalf("mode=all error: %v", err)
		}
		if decAll.Action != ActionAsk {
			t.Fatalf("mode=all did not ask for %q: %+v", cmd, decAll)
		}

		// 2. Starter rules on human & non-human must never panic; non-human must never
		// allow a command containing dynamic args or opaque constructs.
		decH, err := eng.Evaluate(context.Background(), EvalRequest{
			Policy:       starter,
			Command:      cmd,
			HumanStarted: true,
		})
		if err != nil {
			t.Fatalf("starter human error: %v", err)
		}
		decNH, err := eng.Evaluate(context.Background(), EvalRequest{
			Policy:       starter,
			Command:      cmd,
			HumanStarted: false,
		})
		if err != nil {
			t.Fatalf("starter non-human error: %v", err)
		}
		if decH.Opaque && decH.Action != ActionAsk {
			t.Fatalf("opaque human allowed: %q", cmd)
		}
		if decNH.Opaque && decNH.Action != ActionAsk {
			t.Fatalf("opaque non-human allowed: %q", cmd)
		}

		// 3. ALLOW '*' on non-human MUST NEVER match any command with HasDynamicArgs.
		decAllowNH, err := eng.Evaluate(context.Background(), EvalRequest{
			Policy:       allowOnly,
			Command:      cmd,
			HumanStarted: false,
		})
		if err != nil {
			t.Fatalf("allowOnly error: %v", err)
		}
		if decAllowNH.Action == ActionAllow {
			for _, ev := range decAllowNH.Evaluations {
				if ev.Command.HasDynamicArgs {
					t.Fatalf("ALLOW rule matched dynamic command on non-human wake: %q (%+v)", cmd, ev)
				}
			}
		}

		// 4. Static ask matcher and template ask matcher must agree on every static command.
		parsed := ParseCommand(cmd)
		if !parsed.Opaque {
			for _, sc := range parsed.Commands {
				if !sc.HasDynamicArgs && sc.Raw != "" && !strings.ContainsAny(sc.Raw, "\n\r") {
					var tmpl []TmplAtom
					for _, r := range sc.Raw {
						tmpl = append(tmpl, TmplAtom{Kind: TmplLit, Ch: r})
					}
					for _, rule := range starter.Rules {
						if rule.Action != model.BashApprovalActionAsk {
							continue
						}
						m1 := MatchGlobForAsk(rule.Pattern, sc.Raw)
						m2 := GlobIntersectsTemplateForAsk(rule.Pattern, tmpl)
						if m1 != m2 {
							t.Fatalf("MatchGlobForAsk(%q, %q)=%v != GlobIntersectsTemplateForAsk=%v",
								rule.Pattern, sc.Raw, m1, m2)
						}
					}
				}
			}
		}
	})
}
