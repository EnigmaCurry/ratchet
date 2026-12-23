package bashgate

import (
	"math/rand"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func askRule(p string) model.BashApprovalRule {
	return model.BashApprovalRule{Action: model.BashApprovalActionAsk, Pattern: p}
}

func TestAskRulesSeeOptionsAnywhere(t *testing.T) {
	for _, c := range []struct {
		rule, cmd string
		ask       bool
	}{
		{"gh repo delete*", "gh repo delete o/r", true},
		{"gh repo delete*", "gh repo --yes delete o/r", true},
		{"gh repo delete*", "gh repo --yes=true delete o/r", true},
		{"gh repo delete*", "gh --help=false repo delete o/r", true},
		{"gh repo delete*", "gh -R o/r repo --hostname h delete x", true},
		{"gh repo delete*", "gh --a b --c d --e f --g h --i j --k l --m n --o p repo --q r delete x", true},
		{"gh repo delete*", `gh --token "$T" repo delete x`, true},
		{"gh repo delete*", `gh "$F" repo delete x`, true},
		{"gh repo delete*", "gh $F repo delete x", true},
		{"gh repo delete*", "gh repo view delete", false},
		{"gh repo delete*", "gh repo list --json name", false},
		{"gh repo delete*", `gh pr create --title "$T" --body "$B"`, false},
		{"gh repo delete*", "gh -- repo delete x", true},
		{"gh pr merge *--admin*", "gh --admin pr merge 5", true},
		{"gh pr merge *--admin*", "gh pr merge 5 --squash", false},
		{"kubectl delete*", "kubectl --kubeconfig x --v 9 delete pod y", true},
		{"kubectl delete pod*", "kubectl delete --wait=false pod y", true},
		{"kubectl delete pod*", "kubectl delete -n x pod y", true},
		{"kubectl get secret*", "kubectl get -o yaml secret x", true},
		{"docker system prune*", "docker --context x system prune -f", true},
		{"docker volume rm *", "docker volume --x rm v", true},
		{"aws s3 rm *", "aws --profile p s3 --region x rm s3://b", true},
		{"terraform apply *-destroy*", "terraform apply -auto-approve -destroy", true},
		{"terraform apply *-destroy*", "terraform -chdir=x apply -auto-approve -destroy", true},
		{"terraform destroy*", "terraform -chdir=x destroy", true},
		{"npm publish*", "npm --tag x publish", true},
		{"systemctl stop *", "systemctl --user --now stop x", true},
		{"cargo publish*", "cargo --color never publish", true},
		// one program outside the list: words count as they are written
		{"foo bar baz*", "foo --x bar baz", false},
		// redirections are part of the command
		{"dd *", "dd < x > /dev/sda", true},
		{"dd *", "cat x | dd > /dev/sda", true},
		{"dd *", "{ dd; } > /dev/sda", true},
		{"dd *", "dd 2>/dev/null", false},
		{"* > /dev/sd*", "echo x > /dev/sda", true},
		{"cat /etc/shadow*", "cat < /etc/shadow", false},
		// the home folder and paths, however they are spelled
		{"cat ~/.ssh/*", "cat /workspace/home/.ssh/id", true},
		{"cat /workspace/home/.ssh/*", "cat ~/.ssh/id", true},
		{"cat /workspace/home/.ssh/*", `cat "$HOME/.ssh/id"`, true},
		{"cat ~/.ssh/*", "cat ~//.ssh/./id", true},
		{"cat ~/.ssh/*", "cat ~/x/../.ssh/id", true},
		{"cat ~/.ssh/*", "cat ~/.ssh/*", true},
		{"cat /etc/passwd", "cat /etc//passwd", true},
		{"cat /etc/passwd", "cat /etc/./passwd", true},
		{"cat ~/.ssh/*", "cat /workspace/homely/.ssh/id", false},
		{"cat http:/x", "cat http://x", false},
	} {
		if d := withoutLoneWriters(judge(t, c.cmd, true, []model.BashApprovalRule{askRule(c.rule)}), true); (d.Action == ActionAsk) != c.ask {
			t.Errorf("ask %q: %q: %s (%s)", c.rule, c.cmd, d.Action, d.Reason)
		}
	}
}

func TestStarterPresetNamesTheSameActionInOtherWords(t *testing.T) {
	ask := []string{"terraform apply -destroy", "terraform apply -auto-approve --destroy", "git checkout .", "git checkout -q .", "git checkout -- a", "git checkout HEAD -- a",
		"git checkout main a.go", "git checkout HEAD~1 a b", "git checkout ./a", "git checkout ':/'", "git checkout -q main a", "git -C r checkout -- a", "git checkout main -- .",
		"git restore a", "git restore .", "git restore -- a", "git restore --worktree a", "git restore -W a", "git restore -SW a", "git restore --staged --worktree a", "git restore --source=HEAD~1 a", "git restore --source HEAD~1 -- a",
		`git restore "./$F"`, "git -C r restore a", "git reset --hard", "git stash drop", "git clean -fd", "mke2fs /dev/sda", "mkfs.ext4 /dev/sda"}
	for _, res := range []string{"compute droplet", "compute domain", "compute volume", "compute firewall", "kubernetes cluster", "databases", "apps", "registry repository", "vpcs", "projects"} {
		for _, verb := range []string{"delete", "del", "rm", "d"} {
			ask = append(ask, "doctl "+res+" "+verb+" 1", "doctl "+res+" "+verb+" 1 --force", "doctl "+res+" "+verb, "doctl "+res+" --force "+verb+" 1", "doctl --context x "+res+" "+verb+" 1 -f", `doctl `+res+` `+verb+` "$ID"`)
		}
	}
	for _, c := range ask {
		if d := presetAction(c, ""); d.Action != ActionAsk {
			t.Errorf("runs: %q", c)
		}
	}
	for _, c := range []string{"git checkout main", "git checkout -b x origin/main", "git checkout -q main", `git checkout "feature/$B"`, "git restore --staged a", "git restore -S a", "git restore --staged -- a b", "git restore --source=HEAD~1 --staged a",
		"terraform plan", "terraform apply -auto-approve", "doctl compute droplet list", "doctl kubernetes cluster get x", "doctl compute droplet create d1 --size s", "gh pr list --state closed", "gh repo view o/r --json name", "kubectl get pods -n x", "kubectl logs -f p"} {
		if d := presetAction(c, ""); d.Action != ActionAllow {
			t.Errorf("asks: %q: %s", c, d.Reason)
		}
	}
}

func TestWildcardWithAFixedStartIsNoOption(t *testing.T) {
	for _, c := range []string{"rm ./*.log", "rm build/*.o", "rm -v ./*.log ./*.tmp", "rm ~/tmp/*.log", "rm a?.txt", "rm ./[ab].log", "cd x && rm ./*"} {
		if d := presetAction(c, ""); d.Action != ActionAllow && c != "cd x && rm ./*" {
			t.Errorf("asks: %q: %s", c, d.Reason)
		}
	}
	for _, c := range []string{"rm *.log", "rm -v *.log", "rm *", "rm ?.log", "rm [ab].log"} {
		d := presetAction(c, "")
		if d.Action != ActionAsk || !strings.Contains(d.Reason, "starts with a wildcard") || strings.Contains(d.Reason, "variable") {
			t.Errorf("%q: %s: %s", c, d.Action, d.Reason)
		}
	}
	if d := presetAction("rm *.log", ""); !strings.Contains(d.Reason, "write ./ in front of it instead") {
		t.Errorf("no advice in %q", d.Reason)
	}
	if d := presetAction("rm -r *.log", ""); strings.Contains(d.Reason, "instead") {
		t.Errorf("advice that does not help in %q", d.Reason)
	}
	if d := presetAction(`rm "$F" *.log`, ""); !strings.Contains(d.Reason, "variable") {
		t.Errorf("the variable is not mentioned in %q", d.Reason)
	}
	for _, c := range []string{"rm -rf ./*", "rm ./* -r", "rm -f ../*", "rm ./*/../x", "rm ./x* ..", "rm ./*$X", "rm ./{a,b}*", "rm -rf /tmp/*", "rm ./.*"} {
		if d := presetAction(c, ""); d.Action != ActionAsk {
			t.Errorf("runs: %q", c)
		}
	}
}

// TestAnchoredWildcardCoversItsExpansions: an ask rule that matches what a
// wildcard turns into has to match the wildcard. File names here hold no
// spaces; a space next to a rule's wildcard stands between words.
func TestAnchoredWildcardCoversItsExpansions(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	pick := func(s ...string) string { return s[rng.Intn(len(s))] }
	matched := 0
	for i := 0; i < 60000; i++ {
		start, end := pick("./", "a", "d/", "./x", ".", "~/"), pick("", ".log", "b", "/c", "--x")
		var names []string
		for n := 1 + rng.Intn(3); n > 0; n-- {
			mid := ""
			for k := rng.Intn(4); k > 0; k-- {
				mid += pick("a", "b", ".", "-", "--", "x", "log", "-r")
			}
			names = append(names, start+mid+end)
		}
		pattern := "rm "
		for k := 1 + rng.Intn(5); k > 0; k-- {
			pattern += pick("*", "?", "a", "b", ".", "..", "-r", "--", " ", " *", "[a-c]", ".log", "/", "./", "log", names[0])
		}
		tail := pick("", " -v", " z")
		if !MatchGlob(pattern, "rm "+strings.Join(names, " ")+tail) {
			continue
		}
		matched++
		cmd := "rm " + start + "*" + end + tail
		p := ParseCommand(cmd)
		if p.Opaque { // `rm .*/c` can reach .git
			continue
		}
		if len(p.Commands) != 1 {
			t.Fatalf("%q: %+v", cmd, p)
		}
		if !dynamicCommandCouldMatchRule(p.Commands[0], pattern) {
			t.Fatalf("rule %q matches %q but not %q", pattern, strings.Join(names, " "), cmd)
		}
	}
	if matched < 1000 {
		t.Errorf("only %d matching cases", matched)
	}
}

// TestSubcommandTemplateCoversEveryReading compares the template with the plain
// definition: leave out each option, with or without the word after it.
func TestSubcommandTemplateCoversEveryReading(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	words := []string{"a", "b", "c", "-x", "--y", "--z=1", "-q"}
	for i := 0; i < 20000; i++ {
		var ws []string
		for n := 1 + rng.Intn(7); n > 0; n-- {
			ws = append(ws, words[rng.Intn(len(words))])
		}
		var reading []string
		for k := 0; k < len(ws); k++ {
			if !strings.HasPrefix(ws[k], "-") {
				reading = append(reading, ws[k])
				continue
			}
			if rng.Intn(4) == 0 {
				reading = append(reading, ws[k])
			}
			if k+1 < len(ws) && !strings.Contains(ws[k], "=") && !strings.HasPrefix(ws[k+1], "-") && rng.Intn(2) == 0 {
				k++
			}
		}
		rule := strings.Join(append([]string{"gh"}, reading...), " ")
		cmd := "gh " + strings.Join(ws, " ")
		if d := judge(t, cmd, true, []model.BashApprovalRule{askRule(rule)}); d.Action != ActionAsk {
			t.Fatalf("rule %q does not match %q", rule, cmd)
		}
	}
}

func TestUnreadableReasonsSayWhatHelps(t *testing.T) {
	for cmd, says := range map[string]string{
		"git add -u":           "\"-u\" is not on the gate's list for git add. No rule can allow this; approve it once",
		"git merge x":          "Git \"merge\" is not on the gate's list of git commands. No rule can allow this; approve it once",
		"python3 -c 'print()'": "No rule can allow this; approve it once",
		"echo ${X:-1}":         "No rule can allow this; approve it once",
	} {
		d := presetAction(cmd, "")
		if d.Action != ActionAsk || !strings.Contains(d.Reason, says) || d.CanAlwaysAllow {
			t.Errorf("%q: %s, %q", cmd, d.Action, d.Reason)
		}
	}
}
