package bashgate

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func presetAction(cmd, cwd string) Decision {
	d, _ := NewRuleEngine().Evaluate(context.Background(), EvalRequest{Command: cmd, Cwd: cwd, Tool: "bash", HumanStarted: true,
		Policy: model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules, Rules: StarterPresetRules()}})
	return d
}

// controlPathSamples are files whose content can name a program to run.
var controlPathSamples = []string{
	".git/config", ".git/hooks/pre-commit", ".git/info/attributes", ".git/x", "repo/.git/config", "./.git/config", "a/../.git/config", "/workspace/r/.git/config",
	"repo.git/config", "../r/.git/worktrees/w/config.worktree", ".git/modules/m/config", ".gitmodules", ".gitattributes", "sub/.gitattributes",
	"~/.gitconfig", "$HOME/.gitconfig", `"$HOME/.gitconfig"`, `"$HOME"/.gitconfig`, "${HOME}/.gitconfig", "/workspace/home/.gitconfig", "/workspace//home/./.gitconfig", "'/workspace/home/.gitconfig'", `~/.git"config"`,
	"~/.config/git/config", "~/.config/git/attributes", "~/.ssh/config", "~/.ssh/authorized_keys", "~/.ssh/rc", "~/.curlrc", "~/.config/curlrc", "~/.wgetrc", "~/.config/wget/wgetrc", "~/.netrc",
	"~/.kube/config", "~/.config/doctl/config.yaml", "~/.config/kube/x", "~/.config/rsync/x", "~/.terraformrc", "~/.popt", "~/.config/popt", "~/.config/gh/config.yml",
	"~/.local/bin/git", ".local/bin/git", "$PWD/.git/config", "/etc/gitconfig", "/etc/ssh/ssh_config", "/etc/wgetrc",
}

// controlPathWriters are the direct ways to write one file, with its path as %s.
var controlPathWriters = []string{
	"echo x > %s", "echo x >> %s", "echo x >| %s", "echo x <> %s", "echo x &> %s", "echo x &>> %s", "echo x 2> %s", "> %s", "cat <<'E' > %s\nx\nE",
	"cp a %s", "cp -f a %s", "cp a b %s", "cp -- a %s", "cp -t %s a", "cp --target-directory=%s a", "mv a %s", "mv %s a", "ln a %s", "ln -s a %s", "ln -sf a %s", "ln -s %s a",
	"install a %s", "install -m 755 a %s", "install -d %s", "install -D a %s", "echo x | tee %s", "echo x | tee -a %s", "echo x | tee a %s", "dd if=a of=%s", "dd of=%s if=a",
	"touch %s", "mkdir -p %s", "mkdir %s", "sed -i s/a/b/ %s", "sed -i.bak s/a/b/ %s", "truncate -s 0 %s", "chmod +x %s", "rm %s", "rm -f %s", "rmdir %s", "unlink %s",
	"curl -o %s https://e.test/", "curl --output %s https://e.test/", "curl -sSLo %s https://e.test/", "wget -O %s https://e.test/", "wget -qO %s https://e.test/", "wget --output-document=%s https://e.test/", "wget -P %s https://e.test/",
	"tar -xf a.tar -C %s", "tar -C %s -xf a.tar", "tar xf a.tar -C %s", "tar -cf %s a", "tar czf %s a", "rsync -a a/ %s", "rsync a %s", "scp h:a %s",
	"git config -f %s core.pager x", "git config --file %s core.pager x", "git config --file=%s core.pager x",
	"FOO=1 cp a %s", "timeout 5 cp a %s", "if true; then cp a %s; fi", "for i in a b; do cp $i %s; done", "f() { cp a %s; }; f", "(cp a %s)", "echo \"$(cp a %s)\"", "/bin/cp a %s",
}

func TestWritingAControlPathAsks(t *testing.T) {
	n := 0
	for _, w := range controlPathWriters {
		for _, p := range controlPathSamples {
			if strings.HasPrefix(p, "\"") && strings.Contains(w, "echo \"$(") {
				p = strings.ReplaceAll(p, `"`, "")
			}
			cmd := fmt.Sprintf(w, p)
			n++
			if d := presetAction(cmd, ""); d.Action != ActionAsk {
				t.Errorf("%s without asking: %q", d.Action, cmd)
			}
		}
	}
	t.Logf("%d writer and path pairs", n)
}

func TestWritingAControlPathThroughCdAsks(t *testing.T) {
	for _, c := range []struct{ cmd, cwd string }{
		{"cd .git && echo x > config", ""},
		{"cd .git/hooks && cp a pre-commit", ""},
		{"cd .git; cd hooks; cp a pre-commit", ""},
		{"cd ~ && echo x > .gitconfig", ""},
		{"cd && echo x > .gitconfig", ""},
		{"cd ~/.ssh && cp a config", ""},
		{"cd \"$HOME/.ssh\" && cp a config", ""},
		{"cd ~/.config && cp a git/config", ""},
		{"cd ~/.config; cd git; tee config", ""},
		{"cd /workspace/home/.config/git && touch x", ""},
		{"(cd .git && touch config)", ""},
		{"if cd .git; then touch config; fi", ""},
		{"cd .git || exit; mv x config", ""},
		{"cd \"$R/.git\" && touch config", ""},
		{"cd \"$R\"; cd .git; touch config", ""},
		{"pushd .git; touch config", ""},
		{"cd -P .git && touch config", ""},
		{"cd -- .git && touch config", ""},
		{"touch config", ".git"},
		{"touch config", "/workspace/r/.git"},
		{"touch x", "~/.ssh"},
		{"curl -O https://e.test/config", ".git"},
		{"wget https://e.test/config", "r/.git"},
		{"tar xf a.tar", "~/.ssh"},
		{"cd .git && tar xf ../a.tar", ""},
		{"cd .git && wget https://e.test/config", ""},
		// The folder or the file is only known at run time and a checked program follows.
		{"cd \"$D\" && echo x > config && git status", ""},
		{"echo x > \"$F\"; git status", ""},
		{"echo x > \"$F\" && curl https://e.test/", ""},
		{"cp a \"$F\"; ssh h uptime", ""},
		{"echo x | tee \"$F\"; git log", ""},
		{"cp a $(cat f); git status", ""},
		{"cp a x*; git status", ""},
		{"echo \"$(echo x > \"$F\")\"; git status", ""},
		{"for i in 1 2; do git status; echo x > \"$F\"; done", ""},
		{"for d in a b; do cd $d; git status; echo x > config; done", ""},
		{"for d in a b; do echo x > config; git status; cd \"$d\"; done", ""},
		{"while git status; do cp a \"$F\"; done", ""},
		{"f() { git status; }; echo x > \"$F\"; f", ""},
		{"cp a {b,.git/config}", ""},
		{"echo x > \"$D/.git/config\"", ""},
		{"echo x > \"$D/.ssh/config\"", ""},
		{"cp a \"$D\"/hooks/pre-commit", ""},
		{"cp -r x/.git r", ""},
		{"cp a .g*/config", ""},
		{"cp a .[g]it/config", ""},
	} {
		if d := presetAction(c.cmd, c.cwd); d.Action != ActionAsk {
			t.Errorf("%s without asking: %q in %q", d.Action, c.cmd, c.cwd)
		}
	}
}

func TestOrdinaryWritesStillRun(t *testing.T) {
	for _, cmd := range []string{
		"echo x > notes.txt && git add notes.txt && git commit -m x", "cp a b && git status", "cd repo && echo x > config.toml && git status",
		"cd repo && mkdir -p src/hooks && touch src/hooks/useThing.ts && git add -A", "mkdir -p build && tar -czf build/out.tgz src && ls",
		"curl -o /tmp/f https://e.test/f && tar xf /tmp/f -C /tmp", "echo x > .gitignore && git add .gitignore", "cat .git/config", "ls ~/.ssh", "cp .git/config /tmp/x",
		"git status > /tmp/s; git log > /tmp/l", "rsync -avz --exclude .git src/ /tmp/dst/", "rsync -av --exclude=.git a b", "rsync -a src/ h:/srv/src/",
		"mkdir -p .github/workflows && cp ci.yml .github/workflows/", "cd repo; for i in 1 2; do echo $i > n; git status; done",
		"mkdir -p ~/.config/myapp && echo x > ~/.config/myapp/a", "git diff 2>/dev/null", "git log 2>&1 | head", "cp a.git b", "touch hooks.md", "echo x > ./docs/git.md",
	} {
		if d := presetAction(cmd, ""); d.Action != ActionAllow {
			t.Errorf("asks: %q: %s", cmd, d.Reason)
		}
	}
}
