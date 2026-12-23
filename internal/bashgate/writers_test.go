package bashgate

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func judgeIn(t testing.TB, cmd, cwd string, pod, bot map[string]string) Decision {
	t.Helper()
	d, err := NewRuleEngine().Evaluate(context.Background(), EvalRequest{Command: cmd, Cwd: cwd, Tool: "bash", HumanStarted: true, PodEnv: pod, BotEnv: bot,
		Policy: model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules, Rules: StarterPresetRules()}})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// writerCommands has every program of fileWriters, and the subcommands, in
// forms that write and in forms that only read: there is no difference.
var writerCommands = []string{
	"cp a b", "mv a b", "ln -s a b", "install a b", "install -d a", "tee a", "truncate -s 0 a", "patch -p1", "patch --dry-run a p",
	"curl -s https://h/x", "curl -so x https://h/x", "wget -q https://h/x", "wget -qO- https://h/x", "wget --spider https://h/x", "scp h:a b", "rsync -a a b", "rsync -n a b", "sftp h:a b",
	"tar xf a.tar", "tar tf a.tar", "tar cf a.tar b", "unzip a.zip", "unzip -l a.zip", "unzip -p a.zip x",
	"git clone https://h/x", "git -C d clone https://h/x", "git worktree list", "go install ./...", "go -C d install ./a", "go \"$X\" ./a", "cargo install a", "cargo +nightly install a",
	"rename x y a", "link a b", "rcp h:a b", "cpio -i", "bsdtar xf a", "ar x a", "gzip a", "gunzip a.gz", "bzip2 a", "bunzip2 a.bz2", "xz a", "unxz a.xz", "zstd a", "unzstd a.zst",
	"7z x a", "7za x a", "7zr x a", "zip a b", "dpkg -x a b", "dpkg-deb -x a b", "sort a", "shuf a", "split a", "csplit a 1", "uniq a b", "iconv a",
	"kubectl cp p:/a b", "kubectl -n x cp p:/a b", "kubectl \"$X\" p:/a b", "kubectl get $X", "go -C d \"$X\" ./a", "go -C d {install,-v} ./a", "go -C d in\"$X\"stall ./a", "cargo +nightly $X a", "cargo -q $X a",
	"gcp a b", "gmv a b", "gtar xf a", "wget2 https://h/x", "hub clone https://h/x", "./gcp a b", "uv run cp a b", "uv tool run cp a b", "uvx cp a b", "npx cp a b", "mise exec -- cp a b", "mise x -- gcp a b",
	"/bin/cp a b", "FOO=1 cp a b", "'cp' a b", "c\"p\" a b",
}

// TestAWriterNextToATabledProgramAsks: whatever its arguments, in any order and
// nesting. dd is left out: a starter rule asks about it anyway.
func TestAWriterNextToATabledProgramAsks(t *testing.T) {
	forms := []string{"%s; %s", "%s && %s", "%s || %s", "%s | %s", "%s & %s", "%s\n%s", "(%s); %s", "{ %s; }; %s", "if %s; then %s; fi", "for i in 1 2; do %s; %s; done", "while %s; do %s; done", "%s \"$(%s)\"", "x=$(%s); %s", "case x in x) %s;; esac; %s", "export X=$(%s); %s", "for i in $(%s); do %s; done", "cat <<E\n$(%s)\nE\n%s", "cat <<< \"$(%s)\"; %s", "! %s; %s", "until %s; do %s; done"}
	n := 0
	for _, w := range writerCommands {
		for _, other := range []string{"git status", "git --version", "curl -s https://h/y", "wget -q https://h/y", "ssh h ls", "scp a h:b", "sftp h:a", "rsync a h:b", "tar tf b.tar", "kubectl get pods", "terraform plan", "doctl account get", "hub status", "slogin h ls", "uv run git status", "mise x -- git status"} {
			for _, form := range forms {
				for _, cmd := range []string{fmt.Sprintf(form, w, other), fmt.Sprintf(form, other, w)} {
					n++
					if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAsk {
						t.Errorf("runs: %q", cmd)
					}
				}
			}
		}
	}
	t.Logf("%d scripts", n)
	for _, prog := range []string{"git", "curl", "wget", "ssh", "scp", "sftp", "rsync", "tar", "kubectl", "terraform", "doctl"} {
		if !hasOptionTable(prog) {
			t.Errorf("%s has no option table any more", prog)
		}
	}
	for cmd, want := range map[string]string{
		"cp a b && git status":                      "Runs cp, which can write files, in the same command as git; a file written first could change what that program runs.",
		"curl -s https://h/x; curl -s https://h/y":  "Runs curl, which can write files, in the same command as another curl; ",
		"until curl -s https://h/x; do true; done":  "Runs curl, which can write files, in a loop; a file written by one pass could change what curl runs in the next. ",
		"git clone https://h/x && git -C x status":  "Runs git, which can write files, in the same command as another git; ",
		"echo x > b/config && cp a b && git status": "Runs cp, ",
	} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAsk || !strings.Contains(d.Reason, want) {
			t.Errorf("%q: %s, want %q", cmd, d.Reason, want)
		}
	}
}

// TestAWriterAloneRuns: without a program that has an option table, nobody looks
// at the destination. The second half are the documented residuals of that.
func TestAWriterAloneRuns(t *testing.T) {
	cmds := []string{
		"cp ~/Downloads/*.pdf .", "cp ~/proj/*.md /tmp/x", "cp $F out/", "cp a b && make", "cp a b; mv b c; ls c", "for f in *.txt; do cp \"$f\" out/; done",
		"D=-tDIR; cp \"$D\" b", "FLAGS=-v; go test $FLAGS ./... && cp \"$F\" out/", "go install ./... && go vet ./...", "cd x && make && cp a b",
		"git status && git diff && git add ./x", "ssh h ls && kubectl get pods", "git pull && make", "go test ./... && git status", "go test $FLAGS ./... && git status", "cargo +nightly test $T && git status", "go vet ./* && git status",
	}
	for _, w := range writerCommands {
		if !strings.HasPrefix(w, "kubectl \"$X") { // a variable in the place of the subcommand always asks
			cmds = append(cmds, w)
		}
	}
	cmds = append(cmds,
		"cp x ~/.bashrc", "cp x .git/config", "tee ~/.gitconfig < x", "cp evil/bootstrap.sh /workspace/etc/", "curl -o ~/.curlrc https://h/x", "tar xf a.tar -C ~", "patch -o ~/.gitconfig a p",
		"cp evil ~/go/bin/ls; ls", "go install ./a && a", "tar xf a.tar -C ~/go && make", "truncate -s 0 ~/go/bin/gosec; gosec ./...",
	)
	for _, cmd := range cmds {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAllow {
			t.Errorf("asks %q: %s", cmd, d.Reason)
		}
	}
}

// TestPartsOfGitWithoutATable: the advice must be one that helps.
func TestPartsOfGitWithoutATable(t *testing.T) {
	for cmd, want := range map[string]string{
		"git-status": "write it as `git status`", "/usr/lib/git-core/git-receive-pack x": "has no list of known options", "scalar list": "has no list of known options. ",
		"git-lfs pull": "has no list of known options. ", "git-crypt unlock": "has no list of known options. ",
	} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAsk || !strings.Contains(d.Reason, want) {
			t.Errorf("%s %q: %q, want %q", d.Action, cmd, d.Reason, want)
		}
	}
}

// TestCallFolderIsTheSandboxes: the folder of the call is used as it is given.
func TestCallFolderIsTheSandboxes(t *testing.T) {
	for _, c := range []struct {
		cwd, cmd string
		want     Action
	}{
		{"/", "echo x > workspace/home/go/bin/git", ActionAsk},
		{"/", "echo x > home/go/bin/git", ActionAllow},
		{"/tmp", "echo x > ../workspace/home/go/bin/git", ActionAsk},
		{"//workspace/home/go", "echo x > bin/git", ActionAsk},
		{"/workspace/./o//../home/go/", "echo x > bin/git", ActionAsk},
		{"/etc", "echo x > gitconfig", ActionAsk},
		{"/usr/local", "echo x > bin/git", ActionAsk},
		{"", "echo x > home/go/bin/git", ActionAsk},
		{"sub", "echo x > y && git status", ActionAsk}, // not a folder the sandbox can start in
		{"sub", "echo x > y", ActionAllow},
		{"/tmp", "echo x > y && git status", ActionAllow},
	} {
		if d := judgeIn(t, c.cmd, c.cwd, nil, nil); d.Action != c.want {
			t.Errorf("cwd=%q %q: %s (%s)", c.cwd, c.cmd, d.Action, d.Reason)
		}
	}
}

// TestOwnersPathAndHomeCount: the Env of the Pod and of the bot decide what ~ is
// and where programs are looked for.
func TestOwnersPathAndHomeCount(t *testing.T) {
	for _, c := range []struct {
		pod, bot, file string
		want           Action
	}{
		{"PATH=/workspace/bin", "", "/workspace/bin/git", ActionAsk},
		{"PATH=/workspace/bin", "", "bin/git", ActionAsk},
		{"PATH=/workspace/bin", "", "~/go/bin/git", ActionAllow},
		{"", "PATH=/workspace/bin", "bin/git", ActionAsk},
		{"PATH=/workspace/a", "PATH=/workspace/b", "a/git", ActionAsk},
		{"PATH=/workspace/a", "PATH=/workspace/b", "b/git", ActionAsk},
		{"PATH=/workspace/bin/../t/:/usr/bin", "", "t/git", ActionAsk},
		{"PATH=~/tools:/usr/bin", "", "~/tools/git", ActionAsk},
		{"PATH=$HOME/tools:/usr/bin", "", "~/tools/git", ActionAllow}, // literal, as in the container
		{"PATH=node_modules/.bin:/usr/bin", "", "node_modules/.bin/git", ActionAsk},
		{"PATH=.:/usr/bin", "", "git", ActionAsk},
		{"PATH=/usr/bin:", "", "git", ActionAsk},
		{"HOME=/workspace/me", "", "~/.bashrc", ActionAsk},
		{"HOME=/workspace/me", "", "me/.config/mise/config.toml", ActionAsk},
		{"HOME=/workspace/me", "", "~/go/bin/git", ActionAllow}, // PATH still has the default folders
		{"HOME=/workspace/me", "", "/workspace/home/go/bin/git", ActionAsk},
		{"MISE_DATA_DIR=/workspace/m", "", "m/installs/node/bin/node", ActionAsk},
		{"", "", "bin/git", ActionAllow},
	} {
		env := func(s string) map[string]string {
			if k, v, ok := strings.Cut(s, "="); ok {
				return map[string]string{k: v}
			}
			return nil
		}
		if d := judgeIn(t, "echo x > "+c.file, "", env(c.pod), env(c.bot)); d.Action != c.want {
			t.Errorf("pod %q bot %q %q: %s (%s)", c.pod, c.bot, c.file, d.Action, d.Reason)
		}
	}
	for _, cmd := range []string{"cd $GOPATH/..; echo x > .git/config", "cd $GOPATH/bin; echo x > git"} {
		if d := judgeIn(t, cmd, "", map[string]string{"GOPATH": "/workspace/home/go"}, nil); d.Action != ActionAsk {
			t.Errorf("runs: %q", cmd)
		}
	}
}

// TestLoopsCarryTheFolderOver: the next pass starts where the last one ended,
// through chains of any length.
func TestLoopsCarryTheFolderOver(t *testing.T) {
	for _, c := range []struct{ cmd, cwd string }{
		{"for i in 1 2; do cd bin; echo x > git; cd ~/go; done", ""},
		{"for i in 1 2; do echo x > bin/git; cd ~/go; done", ""},
		{"for i in 1 2; do cd bin; cd go; echo x > git; cd ~; done", ""},
		{"for i in 1 2; do for j in 1 2; do cd bin; echo x > git; done; cd ~/go; done", ""},
		{"for i in 1 2 3 4 5 6 7; do echo x > git; cd shims || cd mise || cd share || cd .local || cd home || cd workspace; done", "/"},
		{"for d in a b; do cd src; echo x > b; cd ..; done", ""}, // not everyday enough for code that sees that this is harmless
		{"for i in 1 2; do echo x > config; cd ~/.s?h; done; git status", ""},
	} {
		if d := judgeIn(t, c.cmd, c.cwd, nil, nil); d.Action != ActionAsk {
			t.Errorf("runs: %q in %q", c.cmd, c.cwd)
		}
	}
	for _, cmd := range []string{"for d in a b; do echo x > b; cd /workspace/$d; done", "for d in a b; do cd src; echo x > /tmp/b; cd ..; done", "for d in a b; do cd /workspace/$d; echo x > y; cd ..; done"} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAllow {
			t.Errorf("asks %q: %s", cmd, d.Reason)
		}
	}
}

// TestManyFoldersAreReadFast: folders, passes and redirections multiply.
func TestManyFoldersAreReadFast(t *testing.T) {
	cds := ""
	for i := range 64 {
		cds += fmt.Sprintf("cd /w%d; ", i)
	}
	for _, cmd := range []string{
		cds + strings.Repeat("echo x > a/b; ", 900) + "git status",
		"for i in 1; do " + strings.Repeat("cd a; ", 300) + strings.Repeat("echo x > /a/b; ", 300) + " done; git status",
		"for i in 1; do " + cds + strings.Repeat("cd a/b/c/../..; ", 400) + "echo x > config; done; git status",
	} {
		at := time.Now()
		if d := judgeIn(t, cmd, "", nil, nil); time.Since(at) > 2*time.Second {
			t.Errorf("%s after %s: %.80q", d.Action, time.Since(at), cmd)
		} else {
			t.Logf("%s after %s: %s", d.Action, time.Since(at), d.Reason)
		}
	}
}

// TestRound12Checkers has the commands with which the three checkers of round 12
// got a program or hook past the reading of writer arguments, which is gone.
func TestRound12Checkers(t *testing.T) {
	for _, cmd := range []string{
		"unzip a.zip -d home/go/bin git -l; git status", "unzip a.zip git -d home/go/bin -t; git status", "unzip a.zip git -d home/go/bin -v; git status", "unzip a.zip -d home/go/bin git -p; git status",
		"unzip a.zip -d home/go/bin -x -p; git status", "unzip a.zip -d home/go/bin -x '*.md' -l; git status", "unzip -o h.zip -d .git/hooks -x -p; git commit -qm x",
		`cp "$NONE"-thome/go/bin git; git status`, `cp "$NONE-thome/go/bin" git; git status`, `cp "$(true)"-thome/go/bin git; git status`, `install "$NONE"-thome/go/bin git; git status`,
		`mv "$NONE"-thome/go/bin git; git status`, `ln "$NONE"-thome/go/bin git; git status`, `cp "$NONE"-t.git/hooks pre-commit; git commit -qm x`,
		`E=$NONE-thome/go/bin; cp "$E" git; git status`, `E="$NONE"-thome/go/bin; install "$E" git; git status`, `D=$(echo -thome/go/bin); cp "$D" git; git status`,
		`cp "$NONE"--target-directory=home/go/bin git; git status`, `unzip -q "$NONE"-dhome/go/bin a.zip; git status`, `unzip -q a.zip "$NONE"-dhome/go/bin; git status`,
		`D=-thome/go/bin; cp "$D" git; git status`, `for f in "$NONE"-thome/go/bin; do cp "$f" git; done; git status`, `true -t/workspace/home/go/bin; cp "$_" evil; git status`,
		"cp git -S {x,home/go/bin/git}; git status", "cp git{,x} -t home/go/{bin,x}; git status", "tar xf a.tar -C home -C go/bin; git status", "tar xf a.tar go -C /tmp; git status",
		"patch --dry-run -d ~/go/bin -o git a p && chmod +x ~/go/bin/git && git status", "patch --dry-run -d ~/.ssh -o config a p && ssh h", "patch --dry-run -d .git/hooks -o pre-commit a p && git commit -m x",
		"patch --dry-run --output git --directory ~/go/bin a p && git status", "patch --dry-run -d ~/go -o bin/git a p && git status", `cp e/pre-com"$NONE"mit hooks; git status`, "tar cf h:f x; git status",
	} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAsk {
			t.Errorf("runs: %q", cmd)
		}
	}
}

func engineAsks(t *testing.T, e *RuleEngine, cmd string, human bool, rules ...model.BashApprovalRule) Decision {
	t.Helper()
	d, err := e.Evaluate(context.Background(), EvalRequest{Command: cmd, Tool: "bash", HumanStarted: human, Policy: model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules, Rules: rules}})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// TestLoneWriterSwitch has both settings of loneWritersAsk.
func TestLoneWriterSwitch(t *testing.T) {
	allow := func(p string) model.BashApprovalRule { return model.BashApprovalRule{Action: "allow", Pattern: p} }
	ask := func(p string) model.BashApprovalRule { return model.BashApprovalRule{Action: "ask", Pattern: p} }
	const human, timer = true, false
	for _, c := range []struct {
		cmd      string
		human    bool
		rules    []model.BashApprovalRule
		off, on  Action
		canAllow bool // with the switch on
	}{
		{"cp a b", human, nil, ActionAllow, ActionAsk, true},
		{"cp a b", timer, nil, ActionAsk, ActionAsk, true},
		{"cp a b", human, []model.BashApprovalRule{allow("cp *")}, ActionAllow, ActionAsk, true},
		{"cp a b", timer, []model.BashApprovalRule{allow("cp *")}, ActionAllow, ActionAsk, true},
		{"cp a b", timer, []model.BashApprovalRule{allow("cp a ?")}, ActionAllow, ActionAsk, true},
		{"cp a b", timer, []model.BashApprovalRule{allow("cp a [b]")}, ActionAllow, ActionAsk, true},
		{"cp a b", human, []model.BashApprovalRule{allow("cp a b")}, ActionAllow, ActionAllow, false},
		{"cp a b", timer, []model.BashApprovalRule{allow("cp *"), allow("cp a b")}, ActionAllow, ActionAllow, false},
		{"cp 'a*' b", timer, []model.BashApprovalRule{allow("cp 'a*' b")}, ActionAllow, ActionAllow, false},
		{"cp a b", human, []model.BashApprovalRule{ask("cp *"), allow("cp a b")}, ActionAsk, ActionAsk, true},
		{"cp \"$F\" b", human, []model.BashApprovalRule{allow("cp *")}, ActionAllow, ActionAsk, false},
		{"uv run cp a b", human, []model.BashApprovalRule{allow("uv *")}, ActionAllow, ActionAsk, true},
		{"uv run cp a b", human, []model.BashApprovalRule{allow("uv run cp a b")}, ActionAllow, ActionAllow, false},
		{"kubectl cp p:/a b", human, nil, ActionAllow, ActionAsk, true},
		{"make && cp a b", human, []model.BashApprovalRule{allow("cp a b")}, ActionAllow, ActionAllow, false},
		{"make", human, nil, ActionAllow, ActionAllow, false},
		{"git status", human, nil, ActionAllow, ActionAllow, false},
		{"git status", timer, []model.BashApprovalRule{allow("git *")}, ActionAllow, ActionAllow, false},
		{"echo x > b", human, nil, ActionAllow, ActionAllow, false},
		{"cp a b; git status", human, []model.BashApprovalRule{allow("cp a b")}, ActionAsk, ActionAsk, false},
	} {
		if d := engineAsks(t, &RuleEngine{}, c.cmd, c.human, c.rules...); d.Action != c.off {
			t.Errorf("off, human=%v %q: %s (%s)", c.human, c.cmd, d.Action, d.Reason)
		}
		if d := engineAsks(t, &RuleEngine{loneWritersAsk: true}, c.cmd, c.human, c.rules...); d.Action != c.on || d.CanAlwaysAllow != c.canAllow {
			t.Errorf("on, human=%v %q: %s, can always allow: %v (%s)", c.human, c.cmd, d.Action, d.CanAlwaysAllow, d.Reason)
		}
	}
	// What the card offers has to work.
	d := engineAsks(t, &RuleEngine{loneWritersAsk: true}, "cp a b", human)
	if d := engineAsks(t, &RuleEngine{loneWritersAsk: true}, "cp a b", human, allow(d.SuggestedAllowPattern)); d.Action != ActionAllow {
		t.Errorf("the offered rule %q does not help", d.SuggestedAllowPattern)
	}
	if NewRuleEngine().loneWritersAsk != loneWritersAsk {
		t.Error("the engine does not follow the constant")
	}
}
