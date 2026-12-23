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
	"~/.config/git/config", "~/.config/git/attributes", "~/.ssh/config", "~/.ssh/authorized_keys", "~/.ssh/rc", "~/.curlrc", "~/.config/curlrc", "~/.sqliterc", "~/.config/sqlite3/sqliterc", "~/.wgetrc", "~/.config/wget/wgetrc", "~/.netrc",
	"~/.kube/config", "~/.config/doctl/config.yaml", "~/.config/kube/x", "~/.config/rsync/x", "~/.terraformrc", "~/.popt", "~/.config/popt", "~/.config/gh/config.yml",
	"~/.docker/config.json", "~/.docker/cli-plugins/docker-zz", ".docker/config.json", "~/.config/containers/containers.conf", "/etc/containers/containers.conf", "/etc/docker/daemon.json", "/usr/libexec/docker/cli-plugins/docker-zz",
	"~/.npmrc", ".npmrc", ".yarnrc.yml", "~/.cargo/config.toml", ".cargo/config", "~/.config/pnpm/rc", "~/.local/share/gh/extensions/gh-zz/gh-zz",
	"~/.local/bin/git", ".local/bin/git", "$PWD/.git/config", "/etc/gitconfig", "/etc/ssh/ssh_config", "/etc/wgetrc",
}

// controlPathRedirections write the file %s, which asks wherever they stand.
var controlPathRedirections = []string{
	"echo x > %s", "echo x >> %s", "echo x >| %s", "echo x <> %s", "echo x &> %s", "echo x &>> %s", "echo x 2> %s", "> %s", "cat <<'E' > %s\nx\nE", "{ echo x; } > %s", "echo \"$(echo x > %s)\"", "for i in a b; do echo x > %s; done", "sed -i s/a/b/ %s", "sed -i.bak s/a/b/ %s",
	"git config -f %s core.pager x", "git config --file %s core.pager x", "git config --file=%s core.pager x", "f() { echo x > %s; }; f",
}

// controlPathWriters are the programs that can write it. They ask next to git.
var controlPathWriters = []string{
	"cp a %s", "cp -f a %s", "cp a b %s", "cp -- a %s", "cp -t %s a", "cp --target-directory=%s a", "mv a %s", "mv %s a", "ln a %s", "ln -s a %s", "ln -sf a %s", "ln -s %s a",
	"install a %s", "install -m 755 a %s", "install -D a %s", "echo x | tee %s", "echo x | tee -a %s", "echo x | tee a %s", "dd if=a of=%s", "dd of=%s if=a",
	"curl -o %s https://e.test/", "curl --output %s https://e.test/", "curl -sSLo %s https://e.test/", "wget -O %s https://e.test/", "wget -qO %s https://e.test/", "wget --output-document=%s https://e.test/", "wget -P %s https://e.test/",
	"tar -xf a.tar -C %s", "tar -C %s -xf a.tar", "tar xf a.tar -C %s", "tar -cf %s a", "tar czf %s a", "rsync -a a/ %s", "rsync a %s", "scp h:a %s",
	"FOO=1 cp a %s", "timeout 5 cp a %s", "if true; then cp a %s; fi", "for i in a b; do cp $i %s; done", "(cp a %s)", "echo \"$(cp a %s)\"", "/bin/cp a %s",
}

func TestWritingAControlPathAsks(t *testing.T) {
	n := 0
	writers := append([]string(nil), controlPathRedirections...)
	for _, w := range controlPathWriters {
		writers = append(writers, w+"; git status", "git status; "+w)
	}
	for _, w := range writers {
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
		{"cd .git/hooks && echo x > pre-commit", ""},
		{"cd .git; cd hooks; echo x > pre-commit", ""},
		{"cd ~ && echo x > .gitconfig", ""},
		{"cd && echo x > .gitconfig", ""},
		{"cd ~/.ssh && echo x > config", ""},
		{"cd \"$HOME/.ssh\" && echo x > config", ""},
		{"cd ~/.config && echo x > git/config", ""},
		{"cd ~/.config; cd git; echo x > config", ""},
		{"cd /workspace/home/.config/git && echo x > x", ""},
		{"(cd .git && echo x > config)", ""},
		{"if cd .git; then echo x > config; fi", ""},
		{"cd .git || exit; echo x > config", ""},
		{"cd \"$R/.git\" && echo x > config", ""},
		{"cd \"$R\"; cd .git; echo x > config", ""},
		{"pushd .git; echo x > config", ""},
		{"cd -P .git && echo x > config", ""},
		{"cd -- .git && echo x > config", ""},
		{"echo x > config", ".git"},
		{"echo x > config", "/workspace/r/.git"},
		{"echo x > x", "~/.ssh"},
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
		{"echo x > \"$D/.git/config\"", ""},
		{"echo x > \"$D/.ssh/config\"", ""},
		{"cp -r x/.git r && git status", ""},
	} {
		if d := presetAction(c.cmd, c.cwd); d.Action != ActionAsk {
			t.Errorf("%s without asking: %q in %q", d.Action, c.cmd, c.cwd)
		}
	}
}

func TestOrdinaryWritesStillRun(t *testing.T) {
	for _, cmd := range []string{
		"echo x > notes.txt && git add notes.txt && git commit -m x", "cd repo && echo x > config.toml && git status",
		"cd repo && mkdir -p src/hooks && touch src/hooks/useThing.ts && git add -A", "mkdir -p build && tar -czf build/out.tgz src && ls",
		"echo x > .gitignore && git add .gitignore", "cat .git/config", "ls ~/.ssh", "cp .git/config /tmp/x",
		"git status > /tmp/s; git log > /tmp/l", "rsync -avz --exclude .git src/ /tmp/dst/", "rsync -av --exclude=.git a b", "rsync -a src/ h:/srv/src/",
		"mkdir -p .github/workflows && cp ci.yml .github/workflows/", "cd repo; for i in 1 2; do echo $i > n; git status; done",
		"mkdir -p ~/.config/myapp && echo x > ~/.config/myapp/a", "git diff 2>/dev/null", "git log 2>&1 | head", "cp a.git b", "touch hooks.md", "echo x > ./docs/git.md",
	} {
		if d := withoutLoneWriters(presetAction(cmd, ""), true); d.Action != ActionAllow {
			t.Errorf("asks: %q: %s", cmd, d.Reason)
		}
	}
}
