package bashgate

import (
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestWritingIntoAPathDirAsks: a file there replaces a program for every later
// command, so each redirection asks on each folder of the PATH the Pod really gets.
func TestWritingIntoAPathDirAsks(t *testing.T) {
	n := 0
	for _, d := range model.PodPathDirs {
		spellings := []string{d + "/git"}
		if rest, ok := strings.CutPrefix(d, model.PodHome); ok {
			spellings = append(spellings, "~"+rest+"/git", "$HOME"+rest+"/git", "\"$HOME\""+rest+"/git", "${HOME}/x/.."+rest+"/git")
		}
		for _, s := range spellings {
			for _, w := range controlPathRedirections {
				if strings.Contains(w, "echo \"$(") {
					continue
				}
				cmd := strings.ReplaceAll(w, "%s", s)
				n++
				if a := presetAction(cmd, "").Action; a != ActionAsk {
					t.Errorf("%s: %q", a, cmd)
				}
			}
		}
		if a := presetAction("cd "+d+"; echo x > git", "").Action; a != ActionAsk {
			t.Errorf("%s: %q", a, d)
		}
	}
	t.Logf("%d pairs", n)
}

func TestReplacingAProgramOtherwiseAsks(t *testing.T) {
	for _, cmd := range []string{
		"PATH=/workspace/x:$PATH git status", "PATH=/x; git status", "export PATH=/x; git status", "export PATH", "for PATH in /x; do git status; done",
		"hash -p /workspace/evil git; git status", "alias git=/workspace/evil; git status", "git() { evil; }; git status", "function git { evil; }; git status",
		"enable -f ./x.so git", "BASH_ENV=x make", "GOBIN=/x go install ./a", "CARGO_INSTALL_ROOT=/x cargo install a", "command -p git", "git --git-dir=x status", "git --work-tree=x status",
		"cp evil \"$GOPATH/bin/git\"; git status", "cp evil $CARGO_HOME/bin/ls; ls; git status", "echo x | tee \"$NPM_CONFIG_PREFIX/bin/ls\"; ls; git status", "dd if=evil of=~/go/bin/ls; ls",
		"cd \"$X/go/bin\"; cp /workspace/evil ls; ls; git status", "cd \"$X\"; cp evil go/bin/ls; ls; git status", "cp evil ~/go/bin/{ls,cat}; ls; git status", "cp evil {x,~/go/bin/ls}; ls; git status",
		"mv t/go ~/; tool; git status", "cp -r t/go ~; tool; git status", "cp -r t/. ~/go; tool; git status", "ln -s /workspace/evil ~/go; tool; git status", "cp --parents go/bin/ls ~; ls; git status", "tar xf a.tar -C ~; ls; git status", "cd ~ && tar xf a.tar && ls; git status", "unzip a.zip -d ~/.cargo; tool; git status",
		"tar xf a.tar -C / -C usr/local; tool; git status", "rsync -a t/ ~/ && ls; git status", "mv evil ~/go/bin; git status", "tool; tar xf a.tar -C ~; git status", "for i in 1 2; do ls; tar xf a.tar -C ~; done",
		"for i in 1 2; do cp evil bin/ls; cd ~/go; done; git status", "go install ./a; a; git status", "cargo install a && a; git status", "cargo install --root ~/.cargo a; git status", "cargo install --root=/usr/local a; git status", "cd ~/go/bin; ln -s /workspace/evil/git; git status", "git clone https://h/x ~/go/bin; git status", "git -C ~/go clone https://h/x bin; git status", "git clone https://h/x ~/go; tool; git status",
	} {
		if a := presetAction(cmd, "").Action; a != ActionAsk {
			t.Errorf("%s: %q", a, cmd)
		}
	}
}

func TestLoopVariableOpensAllowRules(t *testing.T) {
	rules := []model.BashApprovalRule{allow("make test"), allow("export *")}
	for cmd, want := range map[string]Action{
		"for CONFIG in /evil; do make test; done": ActionAsk, "for CONFIG in a; do true; done; make test": ActionAsk, "export CONFIG=/evil; make test": ActionAsk, "CONFIG=/evil; make test": ActionAsk,
		"for i in 1 2; do make test; done": ActionAllow, "make test": ActionAllow, "for MAKEFLAGS in x; do make test; done": ActionAsk, "for http_proxy in x; do make test; done": ActionAsk,
	} {
		if d := j9(t, cmd, "", false, rules); d.Action != want {
			t.Errorf("%q: %s", cmd, d.Action)
		}
	}
}

func TestCheckoutOfAPathAsks(t *testing.T) {
	for cmd, want := range map[string]Action{
		"git checkout src/": ActionAsk, "git checkout '*.go'": ActionAsk, "git checkout ./*.go": ActionAsk, "git checkout /workspace/x": ActionAsk, "git checkout ~/x": ActionAsk, "git checkout ..": ActionAsk, "git checkout ../x": ActionAsk,
		"git checkout ./x": ActionAsk, "git checkout src/.env": ActionAsk, "git checkout Cargo.lock": ActionAsk, "git checkout -q src/": ActionAsk, "git -C r checkout src/": ActionAsk, "git checkout ':(glob)*.go'": ActionAsk, "git checkout -- x": ActionAsk,
		"git checkout main": ActionAllow, "git checkout feature/x": ActionAllow, "git checkout HEAD~1": ActionAllow, "git checkout v1.2.3": ActionAllow, "git checkout -b fix/y": ActionAllow, "git checkout -b fix/y main": ActionAllow, "git checkout -": ActionAllow, "git checkout HEAD^": ActionAllow, "git checkout a...b": ActionAllow,
	} {
		if d := presetAction(cmd, ""); d.Action != want {
			t.Errorf("%q: %s, want %s: %s", cmd, d.Action, want, d.Reason)
		}
	}
}

// TestMakingNothingRuns: removing, making empty things and changing modes put no
// content anywhere, so they never ask because of the path.
func TestMakingNothingRuns(t *testing.T) {
	n := 0
	for _, w := range []string{"touch %s", "mkdir -p %s", "mkdir %s", "install -d %s", "truncate -s 0 %s", "chmod +x %s", "chmod 600 %s", "chown a %s", "rm %s", "rm -f %s", "rmdir %s", "unlink %s"} {
		for _, p := range append([]string{"~/go/bin", "/usr/local/bin/x", "x/HEAD", "x/hooks/pre-commit", ".git/index.lock"}, controlPathSamples...) {
			if strings.HasPrefix(w, "rm ") && strings.ContainsAny(strings.ReplaceAll(p, "..", "$"), "$") {
				continue // the starter rules for rm ask on .. and on variables
			}
			cmd := strings.ReplaceAll(w, "%s", p)
			n++
			if d := withoutLoneWriters(presetAction(cmd, ""), true); d.Action != ActionAllow {
				t.Errorf("asks: %q: %s", cmd, d.Reason)
			}
		}
	}
	t.Logf("%d pairs", n)
	for cmd, want := range map[string]Action{
		"mkdir -p ~/.local/bin && git status": ActionAllow, "mkdir -p ~/.ssh && chmod 700 ~/.ssh && ssh h": ActionAllow, "touch ~/go/bin/x; git status": ActionAllow, "chmod +x ~/go/bin/x; x": ActionAllow, "rm -f .git/index.lock && git status": ActionAllow,
		"echo '#!/bin/sh' > ~/go/bin/x; chmod +x ~/go/bin/x": ActionAsk,
		// An empty program does nothing and reports success.
		"touch ~/go/bin/git; chmod +x ~/go/bin/git; git status": ActionAsk, "cd ~/go/bin && chmod +x git; touch git": ActionAsk, "touch ~/go/bin/{git,ls}; chmod +x ~/go/bin/git": ActionAsk, "truncate -s 0 ~/go/bin/git; git status": ActionAsk, "touch x && chmod +x x": ActionAsk,
	} {
		if d := presetAction(cmd, ""); d.Action != want {
			t.Errorf("%q: %s, want %s: %s", cmd, d.Action, want, d.Reason)
		}
	}
}

func TestGitNamesNextToGit(t *testing.T) {
	for cmd, want := range map[string]Action{
		"cat > src/hooks/useAuth.ts <<'E'\nx\nE\ngit add src && git commit -m x": ActionAllow, "echo x > docs/info/a.md && git add docs": ActionAllow, "echo x > .husky/pre-commit && git add .husky": ActionAllow,
		"echo x > config && git status": ActionAsk, "echo x > a/HEAD; git status": ActionAsk, "git status; cp x a/commondir": ActionAsk, "echo x > a/gitdir; git status": ActionAsk, "echo x > a/config; ls": ActionAllow, "echo x > a/hooks/pre-commit; git status": ActionAsk,
	} {
		if d := presetAction(cmd, ""); d.Action != want {
			t.Errorf("%q: %s, want %s: %s", cmd, d.Action, want, d.Reason)
		}
	}
}

func TestLowerCaseNamesThatProgramsReadAsk(t *testing.T) {
	for _, v := range []string{"http_proxy", "https_proxy", "ftp_proxy", "all_proxy", "no_proxy", "rsync_proxy", "npm_config_registry", "yarn_registry"} {
		for _, form := range []string{"for %s in x; do make test; done", "%s=x make test", "%s=x; make test", "export %s=x; make test", "export %s; make test", "read %s; make test", "declare %s=x; make test", "printf -v %s x; make test", "mapfile %s; make test", "select %s in x; do make test; done"} {
			cmd := strings.ReplaceAll(form, "%s", v)
			if d := j9(t, cmd, "", true, []model.BashApprovalRule{allow("make test"), allow("export *")}); d.Action != ActionAsk {
				t.Errorf("%q: %s", cmd, d.Action)
			}
		}
	}
}
