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
	"~/.bash_login", "~/.bash_aliases", "/etc/ld.so.preload",
	"package.json", "web/package.json", "./x/../package.json", "~/package.json", "package.yaml", "package.json5", "composer.json",
	".pnpmfile.cjs", ".pnpmfile.mjs", "pnpm-workspace.yaml", ".yarn/releases/yarn-4.cjs", ".yarn/plugins/x.cjs", "~/.config/yarn/x", "/etc/npmrc", "~/.local/etc/npmrc", "bunfig.toml", "~/.bunfig.toml",
	".eslintrc", ".eslintrc.js", "web/.eslintrc.json", ".eslintrc.yml", "eslint.config.js", "eslint.config.mjs", "web/eslint.config.ts",
	"webpack.config.js", "webpack.config.babel.js", ".webpack/webpack.config.js", ".babelrc", ".babelrc.js", "babel.config.json",
	"pip.conf", ".venv/pip.conf", "/etc/pip.conf", "/etc/xdg/pip/pip.conf", "~/.pip/pip.conf", "~/.config/pip/pip.conf", "setup.cfg", "setup.py", "pkg/setup.py", "pyproject.toml", "~/.pydistutils.cfg",
	"uv.toml", "~/.config/uv/uv.toml", "/etc/uv/uv.toml", "poetry.toml", "~/.config/pypoetry/config.toml",
	"mise.toml", ".mise.toml", "mise.local.toml", ".mise.dev.toml", "mise/config.toml", ".mise/config.toml", ".mise/tasks/x", ".config/mise.toml", ".config/mise/config.toml", ".miserc.toml", ".tool-versions", "/etc/mise/config.toml",
	"rust-toolchain", "rust-toolchain.toml", ".envrc", "sub/.envrc", "~/.pip/x", ".webpack/webpackfile", "~/.config/pip/x", "~/.config/uv/x", "x/.config/mise/conf.d/a", "/etc/mise/conf.d/a", ".yarnrc", ".dockercfg", "~/.lesskey", "~/.lessfilter", "~/_curlrc", "~/_netrc", "~/.terraform.d/x",
	"~/.local/lib/python3.13/site-packages/usercustomize.py", "lib/sitecustomize.py", "usercustomize/__init__.py", "sitecustomize/__init__.py", "~/.local/lib/python3.13/site-packages/x.pth", ".venv/lib/python3.13/site-packages/x.pth", "/usr/local/lib/python3.13/dist-packages/x.pth",
	".pnp.cjs", ".pnp.loader.mjs", "binding.gyp", "node_modules/a/binding.gyp", "~/.rustup/settings.toml", "~/.rustup/toolchains/x/bin/cargo", "~/.composer/config.json", "~/.config/composer/config.json",
	"~/.direnvrc", "~/.config/direnv/direnvrc", "~/.config/go/env",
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
		{"cd ~/.local/lib/python3*/site-packages; echo x > a.pth", ""},
		{"cd ~/.local/lib/python3.13; cd site-packages; echo x > a.pth", ""},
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
		"cat package.json", "jq .scripts package.json > scripts.json", "npm install && npm test", "pip install -r requirements.txt", "echo x > requirements.txt", "echo x > tsconfig.json", "echo x > package.json.txt", "echo x > docs/pip.conf.md",
		"echo x > mise.md", "echo x > src/mise/notes.md", "echo x > setup.md", "echo x > npmrc.example", "echo x > eslint.md", "echo x > src/webpack/a.js", "mkdir -p ~/.config/google && echo x > ~/.config/google/a", "echo x > .envrc.example", "echo x > a.toml", "echo x > model.pth", "echo x > lib/site-packages/a.py", "echo x > customize.py", "cd ~/.local/lib/python3*/site-packages; echo x > a.py",
		// Build recipes and sources are stated limits (docs/design.md).
		"echo x > Makefile", "echo x > justfile", "echo x > Cargo.toml", "echo x > build.rs", "echo x > conftest.py", "echo x > node_modules/a/index.js", "echo x > package-lock.json",
	} {
		if d := withoutLoneWriters(presetAction(cmd, ""), true); d.Action != ActionAllow {
			t.Errorf("asks: %q: %s", cmd, d.Reason)
		}
	}
}

// TestWritingNextToWhatReadsAFolder: the folder is only known when the script runs, and
// a program that loads its settings by name runs in the same script.
func TestWritingNextToWhatReadsAFolder(t *testing.T) {
	readers := []string{"mise ls", "npm ls", "pnpm ls", "yarn list", "composer install", "eslint a.js", "webpack", "webpack-cli", "pip list", "pip3 list", "pip3.13 list", "uv pip list", "poetry install", "pdm list", "bundle list", "go list", "cargo test",
		"rustc a.rs", "rustup show", "direnv status", "gh pr list", "docker ps", "podman ps", "sqlite3 a.db", "less a", "git status", "curl -s https://h/x"}
	for _, reader := range readers {
		for _, form := range []string{`cd "$X"; echo x > a; %`, `cd "$(cat f)" && echo x > a && %`, "cd ~/d*r; echo x > a; %", `cd "$X"; %; echo x >> ./a`, `cd "$X"; { echo x; } > a; ( % )`, "for i in 1 2; do cd s; %; echo x > a; done"} {
			if cmd := strings.Replace(form, "%", reader, 1); presetAction(cmd, "").Action != ActionAsk {
				t.Errorf("runs: %s", cmd)
			}
		}
		for _, form := range []string{"cd s; echo x > a; %", `cd "$X"; echo x > /tmp/a; %`, `cd "$X"; echo x > ~/a; %`, `cd "$X"; %`} {
			cmd := strings.Replace(form, "%", reader, 1)
			if d := presetAction(cmd, ""); d.Action != ActionAllow {
				t.Errorf("asks: %s: %s", cmd, d.Reason)
			}
		}
	}
	// A name that none of them loads runs in any folder; one that some load does not.
	for name, want := range map[string]Action{
		"main.go": ActionAllow, "a.py": ActionAllow, "out.log": ActionAllow, "pr.txt": ActionAllow, "a.csv": ActionAllow, "README.md": ActionAllow, "a.out": ActionAllow, "b.err": ActionAllow, "sub/data.json": ActionAllow, "./out.log": ActionAllow, "json.py": ActionAllow,
		"config.json": ActionAsk, "a/auth.json": ActionAsk, "daemon.json": ActionAsk, "policy.json": ActionAsk, "meta.json": ActionAsk, "package-lock.json": ActionAsk, "npm-shrinkwrap.json": ActionAsk, "package.json": ActionAsk, "setup.py": ActionAsk, "usercustomize.py": ActionAsk, ".eslintrc.json": ActionAsk, "eslint.config.py": ActionAsk, ".mise/tasks/a.py": ActionAsk,
		"config.toml": ActionAsk, "env": ActionAsk, "rc": ActionAsk, "a.sh": ActionAsk, "build.rs": ActionAsk, "a.js": ActionAsk, "a.mjs": ActionAsk, "a.yaml": ActionAsk, "a.yml": ActionAsk, "a.toml": ActionAsk, "a.ini": ActionAsk, "Makefile": ActionAsk, ".log": ActionAsk, ".a.log": ActionAsk, "a.LOG": ActionAsk, "a.log.toml": ActionAsk, "log": ActionAsk, "a.sql": ActionAsk,
	} {
		for _, form := range []string{`cd "$X" && echo x > % && go run .`, `cd "$X"; npm test 2> %`, `mise ls; cd "$(mktemp -d)"; echo x >> %`} {
			cmd := strings.Replace(form, "%", name, 1)
			if d := presetAction(cmd, ""); d.Action != want {
				t.Errorf("%s, want %s: %s: %s", d.Action, want, cmd, d.Reason)
			}
		}
		// git, curl and the others with an option table ask next to every name, as before.
		if cmd := `cd "$X"; echo x > ` + name + "; git status"; presetAction(cmd, "").Action != ActionAsk {
			t.Errorf("runs: %s", cmd)
		}
	}
	for _, c := range []struct {
		name, value, file string
		want              Action
	}{
		{"BASH_ENV", "/workspace/a/e.txt", "e.txt", ActionAsk}, {"BASH_ENV", "/workspace/a/e.txt", "f.txt", ActionAllow}, {"BASH_ENV", "/workspace/a/e.txt", "json.py", ActionAllow}, {"NODE_OPTIONS", "-r /workspace/a/e", "e.json", ActionAsk}, {"NODE_OPTIONS", "-r /workspace/a/e", "index.json", ActionAsk}, {"NODE_OPTIONS", "-r /workspace/a/e", "f.json", ActionAllow},
		{"PYTHONPATH", "/workspace/a", "json.py", ActionAsk}, {"PYTHONPATH", "/workspace/a", "json/__init__.py", ActionAsk}, {"PYTHONPATH", "/workspace/a", "app.py", ActionAllow}, {"KUBECONFIG", "/workspace/a/index.json", "b.json", ActionAllow}, {"PIP_CONFIG_FILE", "/workspace/e", "e.txt", ActionAllow},
		{"PIP_CONFIG_FILE", "/workspace/a/go.mod", "go.mod", ActionAsk}, {"PIP_CONFIG_FILE", "/workspace/a/go.mod", "go.sum", ActionAllow},
	} {
		if d := judgeIn(t, `cd "$X"; echo x > `+c.file+"; go run .", "", map[string]string{c.name: c.value}, nil); d.Action != c.want {
			t.Errorf("%s=%s: %s for %s", c.name, c.value, d.Action, c.file)
		}
	}
	if n := len(strings.Fields(settingsReaders)); n > len(readers) {
		t.Errorf("%d readers, only %d tried", n, len(readers))
	}
	for cmd, want := range map[string]Action{
		// A folder known in part is enough without another program.
		"cd ~/.config/m[i]se; echo x > config.toml": ActionAsk, "cd ~/.config/?ise; echo x > config.toml": ActionAsk, "cd ~/.config/*; echo x > a": ActionAsk, "cd ~/.config/pnp[m]; echo x > rc": ActionAsk, "cd ~/.config/g[h]; echo x > config.yml": ActionAsk,
		"cd {a,b}/.git; echo x > config": ActionAsk, `cd ~/.config/"m${U}ise"; echo x > config.toml`: ActionAsk, "cd ~/.config/${U}git; echo x > ignore": ActionAsk, "cd ~/.config/$(echo mise); echo x > a": ActionAsk, "cd ~/.config && cd \"$X\" && echo x > a; mise ls": ActionAsk,
		"cd .mi${U}se/tasks; echo x > x": ActionAsk, "cd ${U}.mise; echo x > config.toml": ActionAsk, "cd $D/.conf${U}ig/go; echo x > env": ActionAsk, "cd ~/.co${U}nfig/yarn; echo x > x": ActionAsk, "cd $PWD/${U}.webpack; echo x > a": ActionAsk,
		// Two steps are as one.
		`cd ~/.config && cd "$X"; echo x > config.toml`: ActionAsk, "cd ~/.config && cd m*; echo x > config.toml": ActionAsk, "cd ~/.config && cd m*; echo x > ../workspace/a.txt": ActionAllow, "cd ~; cd .config; cd ${U}ise; echo x > a": ActionAsk, `cd ~/.config && cd -P "$X" && echo x > a`: ActionAsk, `cd ~/.config; cd "$X"; cd sub; echo x > a`: ActionAsk,
		"cd ~/.config && cd -P mise && echo x > config.toml": ActionAsk, `cd .git && cd "$X" && echo x > a`: ActionAsk, `cd "$D"; cd .config; cd "$X"; echo x > config.toml`: ActionAsk,
		"cd .venv/lib/*/site*; echo x > a.pth": ActionAsk, "cd .venv/lib/python3.12; cd *-packages; echo x > a.pth": ActionAsk, "cd .venv/lib/*/*; echo x > a.pth": ActionAllow, `cd "$X"; echo x > model.pth`: ActionAllow, "cd .venv/lib/*/site*; echo x > a.txt": ActionAllow,
		`cd ~/.config && cd /"$X"; echo x > config.toml`: ActionAllow, "cd /usr/lib/python3/dist*; echo x > a.pth": ActionAsk, `cd src && cd "$X"; echo x > config.toml`: ActionAllow, `cd ~/.config; ls; cd ~/src; cd "$X"; echo x > /tmp/a`: ActionAllow,
		// Stated limits: nothing in the script says what the folder is.
		`cd "$X"; echo x > config.toml`: ActionAllow, `cd "$(echo ~/.config/mise)"; echo x > config.toml`: ActionAllow, `cd "$X"; echo x > a; make`: ActionAllow,
		`cd "$(mktemp -d)" && echo "package main" > main.go && go run .`: ActionAllow, `cd "$REPO" && cargo build > out.log`: ActionAllow, `cd "$REPO" && gh pr view > pr.txt`: ActionAllow, "for d in a b; do cd $d; npm test > out.log; done": ActionAllow, `cd "$X"; echo x > out.log; echo x > config.toml; mise ls`: ActionAsk,
		// go.mod, go.sum and Cargo.toml are the work itself for their own tool, and only for it.
		"cd \"$(mktemp -d)\" && cat > go.mod <<E && go build\nmodule x\nE": ActionAllow, `go version; cd "$X"; echo x > sub/go.sum; go run .`: ActionAllow, `cd "$X" && echo x > Cargo.toml && cargo build`: ActionAllow, "for d in a b; do cd $d; echo x > go.mod; go build; done": ActionAllow,
		`cd "$X"; echo x > go.mod; go build; git status`: ActionAsk, `cd "$X"; echo x > go.mod; go build; mise ls`: ActionAsk, `mise ls; cd "$X"; echo x > go.mod; go build`: ActionAsk, `cd "$X"; echo x > go.mod; cargo build`: ActionAsk, `cd "$X"; echo x > Cargo.toml; go build`: ActionAsk, `cd "$X"; echo x > Cargo.toml; cargo build; go build`: ActionAsk,
		`cd "$X"; echo x > go.work; go build`: ActionAsk, `cd "$X"; echo x > Cargo.lock; cargo build`: ActionAsk, `cd "$X"; echo x > .cargo/config.toml; cargo build`: ActionAsk, `cd "$X"; echo x > go.mod; echo x > env; go build`: ActionAsk, `cd "$X"; echo x > rust-toolchain.toml; cargo build`: ActionAsk,
		"cd ~/.config/myapp; echo x > a": ActionAllow, "cd src/*; echo x > a": ActionAllow, "cd $REPO; echo x > a; ls": ActionAllow, "cd ./$D/web; echo x > a": ActionAllow, "cd web*; echo x > a": ActionAllow, "for d in a b; do cd $d; npm test; done": ActionAllow,
	} {
		if d := presetAction(cmd, ""); d.Action != want {
			t.Errorf("%s, want %s: %s: %s", d.Action, want, cmd, d.Reason)
		}
	}
}
