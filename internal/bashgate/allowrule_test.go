package bashgate

import (
	"math/rand"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// allowedBy evaluates cmd on a non-human turn, where nothing runs without a rule.
func allowedBy(t testing.TB, cmd string, patterns ...string) bool {
	t.Helper()
	var rules []model.BashApprovalRule
	for _, p := range patterns {
		rules = append(rules, allow(p))
	}
	return judge(t, cmd, false, rules).Action == ActionAllow
}

func TestAllowRuleCoversTheWholeCommand(t *testing.T) {
	for _, tc := range []struct {
		rule, cmd string
		want      bool
	}{
		{"make test", "make test", true},
		{"make test", "make  'test'", true},
		{"make test", "make test all", false},
		{"make*", "make test all", true},
		{"make *", "make", false},
		{"make *", "make 'a b'", true},
		{"*", "make test", true},
		// program word as written
		{"make test", "/usr/bin/make test", false},
		{"make test", "./make test", false},
		{"/usr/bin/make test", "/usr/bin/make test", true},
		{"/usr/bin/make test", "make test", false},
		{"make test", "'make test'", false},
		{"git status", "git -C /srv/r status", false},
		{"git -C /srv/r status", "git -C /srv/r status", true},
		// words stay apart
		{"rm -rf a b", `rm -rf "a b"`, false},
		{"rm -rf 'a b'", `rm -rf "a b"`, true},
		{"rm -rf 'a b'", "rm -rf a b", false},
		{`rm -rf "a b"`, `rm -rf a\ b`, true},
		{`rm -rf a\ b`, `rm -rf "a b"`, true},
		{"rm -rf a?b", "rm -rf a b", false},
		{"rm -rf a?b", "rm -rf 'a b'", true},
		{"rm -rf a[ ]b", "rm -rf a b", false},
		{"ls a", "ls a ''", false},
		{"ls a ''", "ls a ''", true},
		{"ls '*'", "ls '*'", true},
		{"ls '*'", "ls 'x'", false},
		{`ls \*`, "ls '*'", true},
		{"ls ~/x", "ls ~/x", true},
		{"ls ~/x", "ls '~/x'", false},
		{"ls '~/x'", "ls ~/x", false},
		{"ls '~/x'", "ls '~/x'", true},
		{"make D=~/x", "make D=~/x", false}, // only known when it runs
		// variables in front
		{"make test", "CI=1 make test", false},
		{"make test", "FOO=$BAR make test", false},
		{"* make test", "CI=1 make test", false},
		{"*", "CI=1 make test", false},
		{"CI=1 make test", "CI=1 make test", true},
		{"CI=1 make test", "CI='1' make test", true},
		{"CI=1 make test", "CI=2 make test", false},
		{"CI=1 make test", "make test", false},
		{"CI=1 make test", "CI=1 X=2 make test", false},
		{"CI=* make test", "CI=1 make test", false},
		{"CI=1 make test", "'CI=1' make test", false},
		{"make test", "X=1; make test", false},
		{"*", "X=$Y; make test", false},
		// redirections
		{"make test", "make test > log", false},
		{"make test*", "make test > log", false},
		{"make test", "make test 2>&1", false},
		{"make test > log", "make test > log", true},
		{"make test >log", "make test 1> 'log'", true},
		{"make test > log", "make test >> log", false},
		{"make test > log", "make test > log2", false},
		{"make test > log", "make test", false},
		{"make test > log", "make test > log 2>&1", false},
		{"make test > log 2>&1", "make test > log 2>&1", true},
		{"make test > *", "make test > log", false},
		{"make test > ~/log", "make test > ~/log", true},
		{"make test &> log", "make test &> log", true},
		{"psql db", "psql db < f", false},
		{"psql db < f", "psql db < f", true},
		{"psql db < f", "psql db < $F", false},
		{"psql db", "psql db <<< x", false},
		{"psql db", "psql db <<E\nx\nE", false},
		{"psql db <<< x", "psql db <<< x", false},
		{"make test", "{ make test; } > log", false},
		{"make test", "(make test) < f", false},
		{"make test", "{ make test; }", true},
		// loops and choices over unknown words
		{"make test", "for i in 1 2; do make test; done", true},
		{"make test", "for i in $X; do make test; done", false},
		{"make test", "for i in *; do make test; done", false},
		{"make test", "case $X in a) make test;; esac", false},
		{"make test", "case a in a) make test;; esac", true},
		// broken rules match nothing
		{"make test >", "make test", false},
		{"> log", "make test", false},
		{"CI=1", "make test", false},
		// an unclosed quote is ordinary text
		{"echo it's", `echo "it's"`, true},
		{`echo "a`, `echo '"a'`, true},
	} {
		if got := allowedBy(t, tc.cmd, tc.rule); got != tc.want {
			t.Errorf("rule allow %q, command %q: allowed=%v, want %v", tc.rule, tc.cmd, got, tc.want)
		}
	}
}

// bashQuote writes one word for bash in single quotes.
func bashQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// TestAlwaysAllowRoundTrip: the rule stored for an approved command allows that
// command and no other list of arguments.
func TestAlwaysAllowRoundTrip(t *testing.T) {
	words := []string{"a", "b", "a b", "", " ", "'", `"`, "it's", `a"b`, "*", "?", "[a]", "]", `\`, `\n`, `a\ b`, "$", "$X", "$(id)", "`id`", "$'a'",
		"-rf", "--", "-", "~", "~/x", "/srv/build old", "a\nb", "\n", "a\tb", "caf\u00e9", "\u65e5\u672c", "\u00a0", "\u202e", "\U0001F600", "A=1", "a=b c", ">", "> f", "2>&1",
		"<", "&", ";", "|", "#x", "!", "{a,b}", "a,b", "%s", "(", ")", `\u0041`}
	rng := rand.New(rand.NewSource(161))
	type entry struct{ cmd, rule string }
	var all []entry
	seen := map[string]string{}
	for n := 0; n < 3000; n++ {
		argv := []string{"prog"}
		cmd := "prog"
		for i, k := 0, 1+rng.Intn(3); i < k; i++ {
			w := words[rng.Intn(len(words))]
			argv = append(argv, w)
			cmd += " " + bashQuote(w)
		}
		if n%7 == 0 {
			cmd = "V=" + bashQuote(words[rng.Intn(len(words))]) + " " + cmd
		}
		if n%5 == 0 {
			cmd += " > " + bashQuote("out"+words[rng.Intn(len(words))])
		}
		d := judge(t, cmd, false, nil)
		if d.Opaque || !d.CanAlwaysAllow {
			if strings.Contains(cmd, "V=") && strings.Contains(cmd, "~") {
				continue // a ~ in a variable's value is left to approvals
			}
			t.Fatalf("%q offers no rule: %s", cmd, d.Reason)
		}
		rule, err := model.NormalizeAndValidateBashApprovalRule(allow(d.SuggestedAllowPattern))
		if err != nil || rule.Pattern != d.SuggestedAllowPattern {
			t.Fatalf("%q: rule %q does not survive saving: %v", cmd, d.SuggestedAllowPattern, err)
		}
		if !allowedBy(t, cmd, rule.Pattern) {
			t.Fatalf("rule %q does not allow %q", rule.Pattern, cmd)
		}
		if other, dup := seen[rule.Pattern]; dup && other != cmd {
			t.Fatalf("%q and %q store the same rule %q", other, cmd, rule.Pattern)
		}
		seen[rule.Pattern] = cmd
		all = append(all, entry{cmd, rule.Pattern})
	}
	for n := 0; n < 40000; n++ {
		a, b := all[rng.Intn(len(all))], all[rng.Intn(len(all))]
		if a.cmd != b.cmd && allowedBy(t, a.cmd, b.rule) {
			t.Fatalf("rule %q, stored for %q, also allows %q", b.rule, b.cmd, a.cmd)
		}
	}
}

func TestLegacyAlwaysAllowRulesAreIgnored(t *testing.T) {
	old := model.BashApprovalRule{Action: "allow", Pattern: "rm -rf /workspace/build old", Comment: "Added via Approve and always allow"}
	cmd := "rm -rf /workspace/build old"
	if d := judge(t, cmd, false, []model.BashApprovalRule{old}); d.Action != ActionAsk {
		t.Error("a rule stored without quotes still allows a command")
	}
	old.Comment = "mine"
	if d := judge(t, cmd, false, []model.BashApprovalRule{old}); d.Action != ActionAllow {
		t.Error("the owner's own rule must keep working")
	}
}

func FuzzAllowRuleRoundTrip(f *testing.F) {
	f.Add("a b", "", "~/x")
	f.Add("it's", "\\", "$'")
	f.Fuzz(func(t *testing.T, a, b, c string) {
		argv := []string{"prog", a, b, c}
		cmd := SimpleCommand{Argv: argv}
		p := ProposeAllowPattern(cmd)
		if p == "" {
			return
		}
		if strings.ContainsAny(p, "\n\r\t") {
			t.Fatalf("rule %q for %q holds a control character", p, argv)
		}
		for _, other := range [][]string{{"prog", a, b}, {"prog", a + " " + b, c}, {"prog", a, b, c, ""}, {"prog", b, a, c}, {"prog a", b, c}} {
			if strings.Join(other, "\x00") != strings.Join(argv, "\x00") && allowRuleMatches(SimpleCommand{Argv: other}, p) {
				t.Fatalf("rule %q for %q also allows %q", p, argv, other)
			}
		}
	})
}
