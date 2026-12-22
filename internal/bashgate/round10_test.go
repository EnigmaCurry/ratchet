package bashgate

import (
	"math/rand"
	"os/exec"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"mvdan.cc/sh/v3/syntax"
)

// TestWritingIntoAPathDirAsks: a file there replaces a program for every later
// command, so each writer asks on each folder of the PATH the Pod really gets.
func TestWritingIntoAPathDirAsks(t *testing.T) {
	n := 0
	for _, d := range model.PodPathDirs {
		spellings := []string{d + "/git"}
		if rest, ok := strings.CutPrefix(d, model.PodHome); ok {
			spellings = append(spellings, "~"+rest+"/git", "$HOME"+rest+"/git", "\"$HOME\""+rest+"/git", "${HOME}/x/.."+rest+"/git")
		}
		for _, s := range spellings {
			for _, w := range controlPathWriters {
				if strings.Contains(w, "echo \"$(") || s[0] == '~' && strings.Contains(w, "=%s") && strings.Contains(w, "--") {
					continue // bash keeps the ~ in --option=~/x
				}
				cmd := strings.ReplaceAll(w, "%s", s)
				n++
				if a := presetAction(cmd, "").Action; a != ActionAsk {
					t.Errorf("%s: %q", a, cmd)
				}
			}
		}
		for _, cmd := range []string{"cd " + d + " && cp /workspace/evil git", "cd " + d + "; echo x > git", "cp -r x/. " + d, "cp evil/git " + d, "tar xf a.tar -C " + d, "unzip a.zip -d " + d, "scp h:git " + d + "/",
			"rsync -a h:x/ " + d, "wget -P " + d + " https://h/git"} {
			if a := presetAction(cmd, "").Action; a != ActionAsk {
				t.Errorf("%s: %q", a, cmd)
			}
		}
	}
	t.Logf("%d pairs", n)
}

func TestReplacingAProgramOtherwiseAsks(t *testing.T) {
	for _, cmd := range []string{
		"PATH=/workspace/x:$PATH git status", "PATH=/x; git status", "export PATH=/x; git status", "export PATH", "for PATH in /x; do git status; done",
		"hash -p /workspace/evil git; git status", "alias git=/workspace/evil; git status", "git() { evil; }; git status", "function git { evil; }; git status",
		"enable -f ./x.so git", "BASH_ENV=x make", "GOBIN=/x go install ./a", "CARGO_INSTALL_ROOT=/x cargo install a", "command -p git", "git --git-dir=x status", "git --work-tree=x status",
		"cp evil \"$GOPATH/bin/git\"; git status", "cp evil $CARGO_HOME/bin/ls; ls", "echo x | tee \"$NPM_CONFIG_PREFIX/bin/ls\"; ls", "dd if=evil of=~/go/bin/ls; ls",
		"cd \"$X/go/bin\"; cp /workspace/evil ls; ls", "cd \"$X\"; cp evil go/bin/ls; ls", "cp evil ~/go/bin/{ls,cat}; ls", "cp evil {x,~/go/bin/ls}; ls",
		"mv t/go ~/; tool", "cp -r t/go ~; tool", "cp -r t/. ~/go; tool", "ln -s /workspace/evil ~/go; tool", "cp --parents go/bin/ls ~; ls", "tar xf a.tar -C ~; ls", "cd ~ && tar xf a.tar && ls", "unzip a.zip -d ~/.cargo; tool",
		"tar xf a.tar -C / -C usr/local; tool", "rsync -a t/ ~/ && ls", "mv evil ~/go/bin", "tool; tar xf a.tar -C ~", "for i in 1 2; do ls; tar xf a.tar -C ~; done",
		"for i in 1 2; do cp evil bin/ls; cd ~/go; done", "go install ./a; a", "cargo install a && a", "cargo install --root ~/.cargo a", "cargo install --root=/usr/local a", "cd ~/go/bin; ln -s /workspace/evil/git; git status", "git clone https://h/x ~/go/bin", "git -C ~/go clone https://h/x bin", "git clone https://h/x ~/go; tool",
	} {
		if a := presetAction(cmd, "").Action; a != ActionAsk {
			t.Errorf("%s: %q", a, cmd)
		}
	}
}

func TestResultingNamesAreRead(t *testing.T) {
	for _, cmd := range []string{
		"wget -q -P ~ http://h/.curlrc && curl -s http://h/x", "wget --directory-prefix=~ http://h/.curlrc", "wget --directory-prefix=\"$HOME\" http://h/.gitconfig; git status", "cd ~ && wget http://h/.curlrc", "cd ~; wget 'http://h/%2egitconfig?x=1'; git status", "wget -P ~ \"$U\"; git status",
		"wget -P x/.git/ http://h/config", "git clone -q https://h/x ~/.config/git && git status", "git clone https://h/x ~/.ssh", "git clone https://h/x ~", "cd ~ && git clone https://h/.ssh.git", "git clone https://h/x \"$D\"; git -C y status", "git -C ~ clone https://h/x .ssh",
		"mkdir -p x/objects x/refs && echo \"ref: refs/heads/main\" > x/HEAD && printf x > x/config && cd x && git ls-remote ssh://h/r", "git status & cp evil x/config",
		"cp -r t/.config ~ && git status", "cp t/.bashrc ~", "cp -a t/.ssh ~/", "rsync -a t/.config ~", "scp -r h:.ssh ~", "sftp h:x ~/.gitconfig", "sftp h:.gitconfig ~", "cd ~; sftp h:.gitconfig", "sftp h:x \"$F\"; git status", "scp h:.gitconfig ~", "scp 'h:.git*' ~; git status",
		"rsync -a h:.gitconfig ~", "rsync -a h: ~; git status", "scp \"$H:.gitconfig\" ~", "cp \"$D/.gitconfig\" ~", "cp \"$D\" ~; git status", "cp x/* ~; git status", "cp x/.git* ~/; git status", "cp x/{a,.gitconfig} ~", "cp x/.gitconfig \"$D\"",
		"cd ~ && curl -o '#1' 'https://h/{.gitconfig}'; git status", "cp evil/pre-push x/hooks/ && git push", "echo x > hooks/p4-pre-submit; git status",
		"(sleep 1; git status) & F=.git/config; cp evil \"$F\"", "F=.git/config; git status | cp evil \"$F\"", "git status; cp evil \"$F\"", "for i in 1 2; do echo x > a.d/config; done; git status",
		"cp x/config b; git status", "cp x b/hooks/pre-commit; git status", "ln -s x/config b; git status", "mv c b/config; git status", "echo x | tee b/HEAD; git status", "curl -o b/config https://h/; git status", "cp a \"$D\"; git status", "cp evil /workspace/etc", "cd x; cp evil ../etc/", "cd x; cp $X ../etc",
	} {
		if a := presetAction(cmd, "").Action; a != ActionAsk {
			t.Errorf("%s: %q", a, cmd)
		}
	}
	for _, cmd := range []string{
		"touch src/{index,app}.js && git add src", "mkdir -p ./src/{a,b}", "mv a.{js,ts}", "chmod +x bin/{a,b}.py", "cp x.{conf,bak} && git status", "mkdir -p \"$DIR\" && git add ./x", "touch \"$F\"; git status", "cp a \"$D\"", "cp -r a b && git status", "mv a b && git add ./b",
		"cp notes.txt ~/ && git status", "cp x/config y", "tar xf a.tar && git status", "tar xf a.tar -C out && ls out", "cd ~ && tar xf a.tar", "wget https://h/a.tgz && tar xf a.tgz", "cd ~ && wget https://h/a.tgz && ls", "git clone https://h/x && cd x && git status", "git clone https://h/x ~/x && cd ~/x && git log",
		"go install ./...", "cargo install ripgrep", "cd x && go install ./a", "cargo install --root out a && ls out", "unzip a.zip -d out && ls", "mkdir hooks && git status", "touch config && git add config", "cat config && git diff", "rm config && git status", "scp h:a.txt . && git status", "sftp h:a.txt b.txt && git status",
		"ln -s ../a b && git add b", "rsync -a ~/a/ h:b/ && git status", "cp -r proj ~/ && git status", "ls ~/go/bin", "cp ~/go/bin/tool .", "export X=1; make", "make && \\\nmake test", "ls | \\\ngrep x",
	} {
		if d := presetAction(cmd, ""); d.Action != ActionAllow {
			t.Errorf("asks: %q: %s", cmd, d.Reason)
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

// TestBraceWordsMatchBash compares the gate's reading of fixed brace words with
// the installed bash.
func TestBraceWordsMatchBash(t *testing.T) {
	installedBash(t)
	pieces := []string{"{", "}", "{", "}", ",", ",", "a", "b", ".", "/", "..", "1", "3", "-", "0", "'{'", "\"a,b\"", "\\{", "\\,", "''", "{a,b}", "{1..3}", "{c..a}", "{,x}", "{a}", ".git", "~", "~/"}
	rng := rand.New(rand.NewSource(rand.Int63()))
	var words []string
	for len(words) < 6000 {
		var b strings.Builder
		for i, k := 0, 1+rng.Intn(8); i < k; i++ {
			b.WriteString(pieces[rng.Intn(len(pieces))])
		}
		words = append(words, b.String())
	}
	var script strings.Builder
	type entry struct {
		word string
		want []string
	}
	var entries []entry
	for _, s := range words {
		file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader("echo "+s), "")
		if err != nil || len(file.Stmts) != 1 {
			continue
		}
		call, ok := file.Stmts[0].Cmd.(*syntax.CallExpr)
		if !ok || len(call.Args) != 2 {
			continue
		}
		p := &astExtractor{}
		w := p.extractWord(call.Args[1], wordPosArg)
		if p.opaque || !w.hasBrace || w.braces == nil {
			continue
		}
		var want []string
		for _, b := range w.braces {
			text := b.text
			if b.tilde {
				text = "/HOME" + text[1:]
			}
			want = append(want, text)
		}
		entries = append(entries, entry{s, want})
		script.WriteString("printf '%s\\037' " + s + "; printf '\\036'\n")
	}
	c := exec.Command("/bin/bash", "-c", "set -f; "+script.String())
	c.Env = []string{"HOME=/HOME", "PATH=/nowhere"}
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %.300s", err, out)
	}
	got := strings.Split(string(out), "\x1e")
	bad := 0
	for i, e := range entries {
		want := strings.Join(e.want, "\x1f") + "\x1f"
		if got[i] != want {
			if bad++; bad < 15 {
				t.Errorf("%q: gate %q, bash %q", e.word, want, got[i])
			}
		}
	}
	t.Logf("%d words compared, %d differ", len(entries), bad)
	if len(entries) < 300 {
		t.Error("too few words were compared")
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
			if d := presetAction(cmd, ""); d.Action != ActionAllow {
				t.Errorf("asks: %q: %s", cmd, d.Reason)
			}
		}
	}
	t.Logf("%d pairs", n)
	for cmd, want := range map[string]Action{
		"mkdir -p ~/.local/bin && git status": ActionAllow, "mkdir -p ~/.ssh && chmod 700 ~/.ssh && ssh h": ActionAllow, "touch ~/go/bin/x; git status": ActionAllow, "chmod +x ~/go/bin/x; x": ActionAllow, "rm -f .git/index.lock && git status": ActionAllow,
		"mkdir -p ~/.local/bin && cp tool ~/.local/bin/": ActionAsk, "ln -s ~/go/bin b": ActionAsk, "mv ~/.gitconfig x": ActionAsk, "install -m 755 x ~/go/bin/x": ActionAsk, "echo '#!/bin/sh' > ~/go/bin/x; chmod +x ~/go/bin/x": ActionAsk,
		// An empty program does nothing and reports success.
		"touch ~/go/bin/git; chmod +x ~/go/bin/git; git status": ActionAsk, "cd ~/go/bin && chmod +x git; touch git": ActionAsk, "touch ~/go/bin/{git,ls}; chmod +x ~/go/bin/git": ActionAsk, "truncate -s 0 ~/go/bin/gosec; gosec ./...": ActionAsk, "touch x && chmod +x x": ActionAllow,
	} {
		if d := presetAction(cmd, ""); d.Action != want {
			t.Errorf("%q: %s, want %s: %s", cmd, d.Action, want, d.Reason)
		}
	}
}

func TestGitNamesNextToGit(t *testing.T) {
	for cmd, want := range map[string]Action{
		"cat > src/hooks/useAuth.ts <<'E'\nx\nE\ngit add src && git commit -m x": ActionAllow, "echo x > docs/info/a.md && git add docs": ActionAllow, "cp -r a/refs b && git status": ActionAllow, "echo x > .husky/pre-commit && git add .husky": ActionAllow,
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
