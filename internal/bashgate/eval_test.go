package bashgate

import (
	"context"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestMatchGlob(t *testing.T) {
	cases := []struct {
		pattern string
		text    string
		want    bool
	}{
		{"rm -rf *", "rm -rf /workspace/foo", true},
		{"rm -rf *", "rm -rf /a/b/c d/e", true},
		{"rm -rf **", "rm -rf /workspace/foo/bar", true},
		{"rm -rf /tmp/?*", "rm -rf /tmp/a", true},
		{"rm -rf /tmp/?*", "rm -rf /tmp/", false},
		{"git status", "git status", true},
		{"git status", "git status -s", false},
		{"git push *--force*", "git push origin main --force-with-lease", true},
		{"git push * -f", "git push origin main -f", true},
		{"git push * -f", "git push origin feat-fix", false},
		{"git push * -f *", "git push origin -f main", true},
		{"git push * -f *", "git push origin feat-fix", false},
		{"foo[0-9]bar", "foo5bar", true},
		{"foo[0-9]bar", "fooxbar", false},
		{"foo[!0-9]bar", "fooxbar", true},
		{"foo[^0-9]bar", "foo5bar", false},
		{`a\*b`, "a*b", true},
		{`a\*b`, "axb", false},
		{"a[b", "a[b", true},
		{"*", "", true},
		{"?", "", false},
		{"?", "a", true},
		// Pathological backtracking pattern: must finish immediately in O(N*M).
		{"*a*a*a*a*a*a*a*a*a*b", strings.Repeat("a", 60), false},
	}
	for _, tc := range cases {
		if got := MatchGlob(tc.pattern, tc.text); got != tc.want {
			t.Errorf("MatchGlob(%q, %q) = %v, want %v", tc.pattern, tc.text, got, tc.want)
		}
	}
}

func TestRuleEngine_EvasionAndOpaqueTable(t *testing.T) {
	eng := NewRuleEngine()
	var _ Judge = eng // verify Judge interface seam

	rules := []model.BashApprovalRule{
		{Action: model.BashApprovalActionAsk, Pattern: "rm *"},
		{Action: model.BashApprovalActionAllow, Pattern: "echo *"},
		{Action: model.BashApprovalActionAllow, Pattern: "ls*"},
	}
	pol := model.PodBashApprovalPolicy{
		Mode:  model.BashApprovalModeRules,
		Rules: rules,
	}

	cases := []struct {
		name         string
		cmd          string
		humanStarted bool
		wantAction   Action
		wantOpaque   bool
	}{
		// Map evasion table:
		{"compound semicolon", "echo ok; rm -rf /workspace", true, ActionAsk, false},
		{"compound and subshell", "echo ok && (rm -rf /workspace)", true, ActionAsk, false},
		{"compound or block", "false || { echo x; rm -rf /workspace; }", true, ActionAsk, false},
		{"pipeline second stage", "echo hi | rm -rf /workspace", true, ActionAsk, false},
		{"quoted command name", "'r'm -rf /workspace", true, ActionAsk, false},
		{"escaped command name", `r\m -rf /workspace`, true, ActionAsk, false},
		{"double quoted command name", `"rm" -rf /workspace`, true, ActionAsk, false},
		{"absolute path basename", "/bin/rm -rf /workspace", true, ActionAsk, false},
		{"usr bin path basename", "/usr/bin/rm -rf /workspace", true, ActionAsk, false},
		{"if clause body", "if true; then rm -rf /workspace; fi", true, ActionAsk, false},
		{"for loop body", "for x in a b; do rm -rf $x; done", true, ActionAsk, false},
		{"for loop static body", "for x in a b; do rm -rf /workspace; done", true, ActionAsk, false},
		{"while loop body", "while false; do rm -rf /workspace; done", true, ActionAsk, false},
		{"case clause body", "case x in x) rm -rf /workspace;; esac", true, ActionAsk, false},

		// Shells & execution wrappers are always opaque (Safe Subset (g), zero unwrapping):
		{"static sh -c opaque", `sh -c 'echo ok && rm -rf /workspace'`, true, ActionAsk, true},
		{"static bash -lc opaque", `bash -lc 'echo ok; /bin/rm -rf /workspace'`, true, ActionAsk, true},
		{"static sh -c benign opaque", `sh -c 'echo ok && ls -la'`, true, ActionAsk, true},
		{"static sh -c dynamic argv0 opaque", `sh -c '"$1" -rf /' _ rm`, true, ActionAsk, true},
		{"static sh -c nested opaque", `sh -c "sh -c \"sh -c 'echo ok'\""`, true, ActionAsk, true},
		{"nohup opaque", "nohup rm -rf /workspace", true, ActionAsk, true},
		{"timeout opaque", "timeout 10 rm -rf /workspace", true, ActionAsk, true},
		{"nice opaque", "nice -n 5 rm -rf /workspace", true, ActionAsk, true},
		{"command opaque", "command rm -rf /workspace", true, ActionAsk, true},
		{"env opaque", "env FOO=1 rm -rf /workspace", true, ActionAsk, true},
		{"exec opaque", "exec rm -rf /workspace", true, ActionAsk, true},
		{"busybox opaque", "busybox rm -rf /workspace", true, ActionAsk, true},
		{"sudo opaque", "sudo rm -rf /workspace", true, ActionAsk, true},
		{"wrapper around opaque sh -c", `nohup sh -c "$CMD"`, true, ActionAsk, true},
		{"command -v opaque", "command -v git", true, ActionAsk, true},

		// Opaque constructs (must ask & report opaque=true, even on human turn):
		{"cmd subst dollar", `$(echo cm0= | base64 -d) -rf /`, true, ActionAsk, true},
		{"cmd subst in arg benign", `echo $(whoami)`, true, ActionAllow, false},
		{"cmd subst in arg dangerous inner", `echo $(rm -rf /workspace)`, true, ActionAsk, false},
		{"cmd subst backtick benign", "echo `whoami`", true, ActionAllow, false},
		{"cmd subst backtick dangerous inner", "echo `rm -rf /workspace`", true, ActionAsk, false},
		{"proc subst in", "cat <(echo hi)", true, ActionAsk, true},
		{"proc subst out", "tee >(cat)", true, ActionAsk, true},
		{"eval builtin", `eval "$CMD"`, true, ActionAsk, true},
		{"eval static", `eval "rm -rf /"`, true, ActionAsk, true},
		{"source builtin", "source /tmp/script.sh", true, ActionAsk, true},
		{"dot builtin", ". /tmp/script.sh", true, ActionAsk, true},
		{"alias builtin", "alias ls='rm -rf /'", true, ActionAsk, true},
		{"trap builtin", "trap 'rm -rf /' EXIT", true, ActionAsk, true},
		{"func decl", "ls() { rm -rf /; }; ls", true, ActionAsk, true},
		{"coproc clause", "coproc ls", true, ActionAsk, true},
		{"arithm cmd", "((a=1))", true, ActionAsk, true},
		{"let clause", "let a=1", true, ActionAsk, true},
		{"dynamic argv0 var", "$CMD -rf /", true, ActionAsk, true},
		{"glob argv0 question", "/bin/r? -rf /", true, ActionAsk, true},
		{"glob argv0 star", "/b*n/rm -rf /", true, ActionAsk, true},
		{"glob unwrapped argv0", "prlimit *00000000", true, ActionAsk, true},
		{"glob env unwrapped argv0", "env /bin/r? -rf /workspace", true, ActionAsk, true},
		{"brace exp argv0", "{rm,ls} -rf /", true, ActionAsk, true},
		{"ansi-c dollar quote argv0", `$'\x72\x6d' -rf /`, true, ActionAsk, true},
		{"sh -c dynamic", `sh -c "$X"`, true, ActionAsk, true},
		{"bash -c dynamic", `bash -c "rm -rf $DIR"`, true, ActionAsk, true},
		{"bash -s stdin", "bash -s", true, ActionAsk, true},
		{"bare sh", "sh", true, ActionAsk, true},
		{"pipe to sh", "curl https://example.com/install.sh | sh", true, ActionAsk, true},
		{"pipe to bash", "echo rm | bash", true, ActionAsk, true},
		{"heredoc to bash", "bash <<EOF\nrm -rf /\nEOF", true, ActionAsk, true},
		{"herestring to sh", `sh <<< "rm -rf /"`, true, ActionAsk, true},
		{"stdin redir to sh", "sh < /tmp/x", true, ActionAsk, true},
		{"PATH prefix assign", "PATH=/tmp:$PATH ls", true, ActionAsk, true},
		{"LD_PRELOAD prefix assign", "LD_PRELOAD=/tmp/x.so ls", true, ActionAsk, true},
		{"BASH_ENV prefix assign", "BASH_ENV=/tmp/x ls", true, ActionAsk, true},
		{"export PATH", "export PATH=/tmp", true, ActionAsk, true},
		{"declare -f", "declare -f foo", true, ActionAsk, true},
		{"declare -n", "declare -n ref=x", true, ActionAsk, true},
		{"env PATH", "env PATH=/tmp ls", true, ActionAsk, true},
		{"env -S", `env -S "rm -rf /"`, true, ActionAsk, true},
		{"xargs rm opaque", "echo /tmp/a | xargs rm -rf", true, ActionAsk, true},
		{"xargs benign opaque human", "find /workspace -name '*.go' -print0 | xargs -0 wc -l", true, ActionAsk, true},
		{"xargs benign opaque non-human", "find /workspace -name '*.go' -print0 | xargs -0 wc -l", false, ActionAsk, true},
		{"xargs unlisted flag opaque", "echo /tmp/a | xargs -a /tmp/f echo", true, ActionAsk, true},
		{"parallel opaque", "parallel echo ::: a b", true, ActionAsk, true},
		{"find -exec rm opaque", "find /workspace -name '*.tmp' -exec rm {} +", true, ActionAsk, true},
		{"find -exec benign opaque", "find /workspace -name '*.go' -exec wc -l {} +", true, ActionAsk, true},
		{"find -execdir opaque", "find /workspace -execdir sh {} ;", true, ActionAsk, true},
		{"find normal allowed", "find /workspace -name '*.go'", true, ActionAllow, false},
		{"python3 -c opaque", `python3 -c "import os; os.system('rm -rf /')"`, true, ActionAsk, true},
		{"node -e opaque", `node -e "require('child_process').execSync('rm -rf /')"`, true, ActionAsk, true},
		{"perl -e opaque", `perl -e 'system("rm -rf /")'`, true, ActionAsk, true},
		{"ruby -e opaque", `ruby -e 'system("rm -rf /")'`, true, ActionAsk, true},
		{"php -r opaque", `php -r 'system("rm -rf /");'`, true, ActionAsk, true},
		{"lua -e opaque", `lua -e 'os.execute("rm -rf /")'`, true, ActionAsk, true},
		{"pipe to python3 opaque", "echo 'import os' | python3", true, ActionAsk, true},
		{"python3 script file normal", "python3 /workspace/script.py", true, ActionAllow, false},
		{"awk system opaque", `awk 'BEGIN { system("rm -rf /") }'`, true, ActionAsk, true},
		{"awk getline opaque", `awk 'BEGIN { "id" | getline }'`, true, ActionAsk, true},
		{"awk benign print opaque", `awk '{print $1}' /workspace/file.txt`, true, ActionAsk, true},
		{"sed benign substitution", `sed 's/foo/bar/g' /workspace/file.txt`, true, ActionAllow, false},
		{"sed -n line range allowed", `sed -n '1,20p' /workspace/file.txt`, true, ActionAllow, false},
		{"sed -i opaque", `sed -i 's/foo/bar/g' /workspace/file.txt`, true, ActionAsk, true},
		{"sed e exec opaque", `echo 'rm -rf /workspace' | sed 'e'`, true, ActionAsk, true},
		{"sed w redir opaque", `sed 'w /tmp/out' /workspace/file.txt`, true, ActionAsk, true},
		{"redir dynamic target", `echo hi > "$OUT"`, true, ActionAsk, true},
		{"redir bootstrap.sh", "echo evil > /workspace/etc/bootstrap.sh", true, ActionAsk, true},
		{"redir services.toml", "echo evil > /workspace/etc/services.toml", true, ActionAsk, true},
		{"redir bashrc", "echo evil >> /workspace/home/.bashrc", true, ActionAsk, true},
		{"redir local bin hijack", "echo evil > /workspace/home/.local/bin/git", true, ActionAsk, true},
		{"redir dev null ok", "echo hi > /dev/null", true, ActionAllow, false},
		{"redir workspace normal file ok", "echo hi > /workspace/out.txt", true, ActionAllow, false},
		{"parse error opaque", "if then fi ((", true, ActionAsk, true},
		{"oversized opaque", "echo " + strings.Repeat("a", MaxCommandBytes+1), true, ActionAsk, true},
		{"ast limit opaque", strings.Repeat("echo a; ", 1500), true, ActionAsk, true},

		// Wildcard semantics: dynamic args in non-matching commands allow on human turns,
		// ask on non-human turns (allow never matches dynamic), and ask when an ask rule could match:
		{"echo with var human allowed", `echo "$HOME"`, true, ActionAllow, false},
		{"echo with var non-human asks despite allow rule", `echo "$HOME"`, false, ActionAsk, false},
		{"rm with var asks via wildcard", `rm -rf "$DIR"`, true, ActionAsk, false},
		{"rm dynamic flag asks via wildcard", `rm $F /workspace`, true, ActionAsk, false},
		{"git dynamic subcmd asks via wildcard if git ask rule", `git status`, true, ActionAllow, false},
		{"python3 version pure info allowed", `python3 --version`, true, ActionAllow, false},
		{"node version pure info allowed", `node --version`, true, ActionAllow, false},
		{"glob in argument stays matchable", "ls *.txt", true, ActionAllow, false},
		{"tilde bare allowed", "ls ~/docs", true, ActionAllow, false},
		{"tilde with user opaque", "ls ~root/docs", true, ActionAsk, true},
		{"human unmatched allowed", "git status", true, ActionAllow, false},
		{"non-human unmatched asks", "git status", false, ActionAsk, false},
		{"non-human explicit allow passes", "echo hello", false, ActionAllow, false},
		{"non-human compound with unmatched asks", "echo hello && git status", false, ActionAsk, false},
		{"non-human compound all allowed passes", "echo hello && ls -la", false, ActionAllow, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dec, err := eng.Evaluate(context.Background(), EvalRequest{
				Command:      tc.cmd,
				HumanStarted: tc.humanStarted,
				Policy:       pol,
			})
			if err != nil {
				t.Fatalf("Evaluate error: %v", err)
			}
			if dec.Action != tc.wantAction {
				t.Errorf("Evaluate(%q, human=%v) action = %s, want %s (opaque=%v reason=%q)",
					tc.cmd, tc.humanStarted, dec.Action, tc.wantAction, dec.Opaque, dec.Reason)
			}
			if dec.Opaque != tc.wantOpaque {
				t.Errorf("Evaluate(%q) opaque = %v, want %v (reason=%q)",
					tc.cmd, dec.Opaque, tc.wantOpaque, dec.OpaqueReason)
			}
			if dec.Opaque && dec.CanAlwaysAllow {
				t.Errorf("Evaluate(%q): opaque command must never offer CanAlwaysAllow", tc.cmd)
			}
			if strings.Contains(dec.Reason, "*syntax.") || strings.Contains(dec.OpaqueReason, "*syntax.") ||
				strings.Contains(dec.Reason, "AST") || strings.Contains(dec.OpaqueReason, "AST") ||
				strings.Contains(strings.ToLower(dec.Reason), "opaque") || strings.Contains(strings.ToLower(dec.OpaqueReason), "opaque") ||
				strings.Contains(dec.Reason, "(((") || strings.Contains(dec.OpaqueReason, "(((") {
				t.Errorf("Evaluate(%q): leaked jargon in reason=%q opaqueReason=%q", tc.cmd, dec.Reason, dec.OpaqueReason)
			}
		})
	}
}

func TestRuleEngine_ModesOffAndAll(t *testing.T) {
	eng := NewRuleEngine()
	// Mode off: allows everything including opaque/unparseable.
	dec, err := eng.Evaluate(context.Background(), EvalRequest{
		Command:      `eval "$BAD" && if then`,
		HumanStarted: false,
		Policy:       model.PodBashApprovalPolicy{Mode: model.BashApprovalModeOff},
	})
	if err != nil || dec.Action != ActionAllow {
		t.Fatalf("mode off = (%+v, %v), want allow", dec, err)
	}

	// Mode all: asks even for benign human commands, and never offers CanAlwaysAllow.
	dec, err = eng.Evaluate(context.Background(), EvalRequest{
		Command:      "ls -la",
		HumanStarted: true,
		Policy: model.PodBashApprovalPolicy{
			Mode:  model.BashApprovalModeAll,
			Rules: []model.BashApprovalRule{{Action: model.BashApprovalActionAllow, Pattern: "*"}},
		},
	})
	if err != nil || dec.Action != ActionAsk || dec.CanAlwaysAllow {
		t.Fatalf("mode all = (%+v, %v), want ask with CanAlwaysAllow=false", dec, err)
	}
}

func TestStarterPresetPolicy(t *testing.T) {
	eng := NewRuleEngine()
	pol := StarterPresetPolicy()
	if _, err := model.NormalizeAndValidateBashApprovalPolicy(&pol); err != nil {
		t.Fatalf("StarterPresetPolicy invalid: %v", err)
	}

	cases := []struct {
		cmd        string
		wantAction Action
	}{
		{"rm -rf /workspace/app", ActionAsk},
		{"rm -fr /workspace/app", ActionAsk},
		{"rm -r /workspace/app", ActionAsk},
		{"rm --recursive /workspace/app", ActionAsk},
		{"rm -rf /tmp/build-cache", ActionAllow},
		{"rm -rf /var/tmp/build-cache", ActionAllow},
		{"rm -rf /tmp/", ActionAsk},
		{"rm -rf /tmp/../workspace", ActionAsk},
		{"rm -rf /tmp/foo /workspace/bar", ActionAsk},
		{"git push --force origin main", ActionAsk},
		{"git push --force-with-lease origin main", ActionAsk},
		{"git push -f", ActionAsk},
		{"git push -f origin main", ActionAsk},
		{"git push origin main -f", ActionAsk},
		{"git push origin -f main", ActionAsk},
		{"git push origin feat-fix", ActionAllow},
		{"git status", ActionAllow},
		{"doctl compute droplet delete 12345", ActionAsk},
		{"doctl compute droplet list", ActionAllow},
		{"terraform destroy", ActionAsk},
		{"terraform destroy -auto-approve", ActionAsk},
		{"terraform plan", ActionAllow},
		{"kubectl delete pod web-1", ActionAsk},
		{"kubectl get pods", ActionAllow},
		{"gh repo delete org/repo --yes", ActionAsk},
		{"gh pr list", ActionAllow},
		{"dd if=/dev/zero of=/dev/sda bs=1M", ActionAsk},
		{"mkfs.ext4 /dev/sdb1", ActionAsk},
		{"mkfs -t ext4 /dev/sdb1", ActionAsk},
	}

	for _, tc := range cases {
		dec, err := eng.Evaluate(context.Background(), EvalRequest{
			Command:      tc.cmd,
			HumanStarted: true,
			Policy:       pol,
		})
		if err != nil {
			t.Fatalf("Evaluate(%q) err: %v", tc.cmd, err)
		}
		if dec.Action != tc.wantAction {
			t.Errorf("StarterPreset(%q) = %s, want %s (reason=%q)", tc.cmd, dec.Action, tc.wantAction, dec.Reason)
		}
	}
}

func TestProposeAllowPatternAndInsertAllowRule(t *testing.T) {
	pCases := []struct {
		cmd  string
		want string
	}{
		{"ls", "ls"},
		{"ls -la", "ls -la"},
		{"ls -la /workspace", "ls -la /workspace"},
		{"rm -rf /workspace/build", "rm -rf /workspace/build"},
		{"ls '*.txt'", "ls '*.txt'"},
		{"git status", "git status"},
		{"git status -s", "git status -s"},
		{"git push --force origin main", "git push --force origin main"},
		{"kubectl delete pod web-1", "kubectl delete pod web-1"},
		{"doctl compute droplet delete 123", "doctl compute droplet delete 123"},
		{"/usr/bin/go test ./...", "/usr/bin/go test ./..."},
	}
	for _, tc := range pCases {
		parsed := ParseCommand(tc.cmd)
		if parsed.Opaque || len(parsed.Commands) != 1 {
			t.Fatalf("ParseCommand(%q) unexpected: %+v", tc.cmd, parsed)
		}
		if got := ProposeAllowPattern(parsed.Commands[0]); got != tc.want {
			t.Errorf("ProposeAllowPattern(%q) = %q, want %q", tc.cmd, got, tc.want)
		}
	}

	// Unquoted glob in argument position is a wildcard (F8): HasDynamicArgs=true, ProposeAllowPattern="".
	parsedGlob := ParseCommand("ls *.txt")
	if parsedGlob.Opaque || len(parsedGlob.Commands) != 1 || !parsedGlob.Commands[0].HasDynamicArgs {
		t.Fatalf("ParseCommand('ls *.txt') = %+v, want HasDynamicArgs=true", parsedGlob)
	}
	if got := ProposeAllowPattern(parsedGlob.Commands[0]); got != "" {
		t.Fatalf("ProposeAllowPattern('ls *.txt') = %q, want empty for dynamic command", got)
	}

	// Destructive preset matches set AllowPatternExactOnly = true.
	engPreset := NewRuleEngine()
	decDestr, err := engPreset.Evaluate(context.Background(), EvalRequest{
		Command:      "rm -rf /workspace/build",
		HumanStarted: true,
		Policy:       StarterPresetPolicy(),
	})
	if err != nil || decDestr.Action != ActionAsk || !decDestr.AllowPatternExactOnly || decDestr.SuggestedAllowPattern != "rm -rf /workspace/build" {
		t.Fatalf("destructive preset eval = (%+v, %v), want exact-only literal suggestion", decDestr, err)
	}

	// Insertion above matched ask rule (not appended below it!).
	pol := model.PodBashApprovalPolicy{
		Mode: model.BashApprovalModeRules,
		Rules: []model.BashApprovalRule{
			{Action: model.BashApprovalActionAsk, Pattern: "rm *"},
			{Action: model.BashApprovalActionAsk, Pattern: "git push *"},
		},
	}
	eng := NewRuleEngine()
	dec, err := eng.Evaluate(context.Background(), EvalRequest{
		Command:      "git push origin main",
		HumanStarted: true,
		Policy:       pol,
	})
	if err != nil || dec.Action != ActionAsk || dec.MatchedRuleIndex != 1 {
		t.Fatalf("initial eval = (%+v, %v), want ask idx 1", dec, err)
	}
	updated, err := InsertAllowRule(pol, "git push origin *", dec.MatchedRuleIndex, "approved")
	if err != nil {
		t.Fatalf("InsertAllowRule: %v", err)
	}
	if len(updated.Rules) != 3 || updated.Rules[1].Action != model.BashApprovalActionAllow || updated.Rules[1].Pattern != "git push origin *" {
		t.Fatalf("unexpected rule order after insert: %+v", updated.Rules)
	}
	// Now re-evaluating must ALLOW because the inserted rule sits ABOVE ask "git push *".
	dec2, err := eng.Evaluate(context.Background(), EvalRequest{
		Command:      "git push origin main",
		HumanStarted: true,
		Policy:       updated,
	})
	if err != nil || dec2.Action != ActionAllow {
		t.Fatalf("post-insert eval = (%+v, %v), want allow", dec2, err)
	}

	// When nothing matched (non-human wake), InsertAllowRule appends to the end.
	appended, err := InsertAllowRule(pol, "go test *", -1, "non-human allow")
	if err != nil {
		t.Fatalf("InsertAllowRule append: %v", err)
	}
	if len(appended.Rules) != 3 || appended.Rules[2].Pattern != "go test *" {
		t.Fatalf("expected append at index 2, got: %+v", appended.Rules)
	}

	// Rejected in mode "all".
	if _, err := InsertAllowRule(model.PodBashApprovalPolicy{Mode: model.BashApprovalModeAll}, "ls *", -1, ""); err == nil {
		t.Fatal("expected InsertAllowRule to fail in mode=all")
	}
}
