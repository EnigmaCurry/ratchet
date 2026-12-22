package bashgate

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func judgeIn(t *testing.T, cmd, cwd string, pod, bot map[string]string) Decision {
	t.Helper()
	d, err := NewRuleEngine().Evaluate(context.Background(), EvalRequest{Command: cmd, Cwd: cwd, Tool: "bash", HumanStarted: true, PodEnv: pod, BotEnv: bot,
		Policy: model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules, Rules: StarterPresetRules()}})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// TestEveryWordOfAWriterIsADestination has one line per command; the reasons
// are the ones an owner reads.
func TestEveryWordOfAWriterIsADestination(t *testing.T) {
	const (
		writes   = "Writes to "
		names    = "the gate cannot tell which word of the command is written"
		expands  = "once it is expanded"
		homeName = "into the home folder, next to"
		tree     = "a folder with unknown contents at"
		anyName  = "whose name is not known"
	)
	for _, c := range []struct{ cmd, reason string }{
		// options after the names, and values in separate words
		{"install git ~/go/bin/git -m 755 && git status", writes},
		{"install git ~/go/bin/git --mode 755 && git status", writes},
		{"install git ~/go/bin/git -o ryan && git status", writes},
		{"cp git ~/go/bin/git -S .bak && git status", writes},
		{"cp git ~/go/bin/git --suffix .bak && git status", writes},
		{"cp git ~/go/bin/git --no-preserve timestamps && git status", writes},
		{"cp pre .git/hooks/pre-commit -S .b && git commit -m x", writes},
		// values in the same word, bundles, long and shortened names
		{"install -S.old git ~/go/bin/git", writes},
		{"install -Svold gc ~/.gitconfig", writes},
		{"install --debug git ~/go/bin/git", writes},
		{"install -odaemon git ~/go/bin/git", writes},
		{"install -gdocker git ~/go/bin/git", writes},
		{"cp -at.git/hooks x/pre-commit", writes},
		{"cp --target=.git/hooks x", writes},
		{"cp --par go/bin/git ~", writes},
		{"cp --weird x ~ && git status", homeName},
		{"cp --weird=~/go/bin x", writes},
		{"unzip a.zip -d~/go && ls", tree},
		{"unzip -od~/go a.zip && ls", tree},
		{"patch -o/workspace/home/.gitconfig a p && git status", writes},
		{"patch --output=/workspace/home/.gitconfig a p", writes},
		{"patch -r .git/config a p", writes},
		{"patch -p1 < x && git status", "Applies a patch"},
		{"cd ~ && patch -p1 < x && curl -s https://h/x", homeName},
		// wildcards and variables below the home folder
		{"cp git ~/go/b?n && git status", expands},
		{"install git ~/go/b?n && git status", expands},
		{"mv git ~/go/b?n && git status", expands},
		{"rsync git ~/go/b?n && git status", expands},
		{"scp h:git ~/go/b?n && git status", expands},
		{"ln -s /x/git ~/go/b?n && git status", expands},
		{`cp x ~/"$F" && curl -s https://h/x`, expands},
		{"tee ~/go/b[i]n/git < x", expands},
		{"cp x $HOME/$F", expands},
		{"cp x /worksp?ce/home/go/b?n/git; ls", expands},
		{"cd / && cp x worksp*/home/go/b?n/git; ls", expands},
		// the last word is not a folder
		{"cp -rT t ~ && git status", homeName},
		{"cp -r --no-target-directory t ~ && git status", homeName},
		{"mv -T t ~ && git status", homeName},
		{"cp -rT t ~/go && ls", tree},
		// names from addresses
		{"wget -q -P ~ 'ftp://H/.gitconfig;type=a' && git status", homeName},
		{"wget -q -P ~ 'ftp://H/[.]gitconfig' && git status", homeName},
		{"wget -q -P ~ 'ftp://H/*config' && git status", homeName},
		{"wget -q 'ftp://H/con*' && git status", anyName},
		{"curl -s -o '/workspace/home/go/#1/ls' 'http://H/{bin}' && ls", expands},
		{"curl -s -o '/workspace/home/#1' 'http://H/{.gitconfig}'", expands},
		{"scp scp://h/x/%2egitconfig ~/; git status", homeName},
		{"cd ~/go && git clone https://h/bin/.git/", writes},
		{"cd ~/go && git clone u@h:bin.git", writes},
		{"cd ~/go && git clone 'https://h/b%69n'; ls", tree},
		{"cd ~ && git clone https://u@.ssh:22", writes},
		// backups
		{"cp -b -S fig a ~/.gitcon", writes},
		{"mv --suffix=fig a con; git status", "next to git"},
		{"cp -b a b && git status", anyName},
		// words that are only read by the look of it
		{"cp config config.bak && git status", names},
		{"mv config config.old && git add -A", names},
		{"cp a/config b/config.txt && git status", names},
		{"cp ~/.bashrc /tmp/x && git status", names},
		{"tar xf a.tar .git/config && git status", names},
		{"unzip a.zip .git/config && git status", names},
		// parts of git without a table
		{"git-status", "write it as `git status`"},
		{"/usr/lib/git-core/git-receive-pack x", "has no list of known options"},
		{"scalar list", "has no list of known options. "},
		{"git-lfs pull", "has no list of known options. "},
		{"git-crypt unlock", "has no list of known options. "},
	} {
		if d := judgeIn(t, c.cmd, "", nil, nil); d.Action != ActionAsk || !strings.Contains(d.Reason, c.reason) {
			t.Errorf("%s %q: %q, want %q", d.Action, c.cmd, d.Reason, c.reason)
		}
	}
	for _, cmd := range []string{
		"cp ~/.bashrc /tmp/x", "cp ~/.gitconfig ~/.gitconfig.bak", "scp h:.bashrc ./remote-bashrc", "cp config config.bak",
		"cp a b && git status", "cp -r src dst && git status", "mv a b && git add -A", "cp -p x.go y.go && git diff",
		"install -Dm755 build/x out/x && git status", "install -m 644 a b out/ && git status", "ln -s ../a b && git status",
		"rsync -a src/ dst/ && git status", "scp h:x.txt . && git status", "tar xzf a.tgz && git status", "unzip -q a.zip -d out && ls",
		"curl -sLo x.tgz https://h/x.tgz && git status", "wget -q https://h/x.tgz && git status", "wget -q -P dl https://h/ && git status",
		"git clone https://h/a/b.git && cd b && git status", "git clone git@h:a/b && make", "patch -p1 < x", "patch a.c x.diff && ls",
		`for f in *.txt; do cp "$f" out/; done && git status`, "tee log.txt < x && git status", "cp -rT t ~",
	} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAllow {
			t.Errorf("asks %q: %s", cmd, d.Reason)
		}
	}
}

// TestCallFolderIsTheSandboxes: the folder of the call is used as it is given.
func TestCallFolderIsTheSandboxes(t *testing.T) {
	for _, c := range []struct {
		cwd, cmd string
		want     Action
	}{
		{"/", "cp x workspace/home/go/bin/git", ActionAsk},
		{"/", "cp x home/go/bin/git", ActionAllow},
		{"/tmp", "cp x ../workspace/home/go/bin/git", ActionAsk},
		{"//workspace/home/go", "cp x bin/git", ActionAsk},
		{"/workspace/./o//../home/go/", "cp x bin/git", ActionAsk},
		{"/etc", "cp x gitconfig", ActionAsk},
		{"/usr/local", "cp x bin/git", ActionAsk},
		{"", "cp x home/go/bin/git", ActionAsk},
		{"sub", "cp x y && git status", ActionAsk}, // not a folder the sandbox can start in
		{"sub", "cp x y", ActionAllow},
		{"/tmp", "cp x y && git status", ActionAllow},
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
		pod, bot, cmd string
		want          Action
	}{
		{"PATH=/workspace/bin", "", "cp x /workspace/bin/git && git status", ActionAsk},
		{"PATH=/workspace/bin", "", "cp x bin/git", ActionAsk},
		{"PATH=/workspace/bin", "", "echo x > bin/git", ActionAsk},
		{"PATH=/workspace/bin", "", "tar xf a.tar && ls", ActionAsk},
		{"PATH=/workspace/bin", "", "cp x/git b?n && ls", ActionAsk},
		{"PATH=/workspace/bin", "", "cp x ~/go/bin/git", ActionAllow},
		{"", "PATH=/workspace/bin", "cp x bin/git", ActionAsk},
		{"PATH=/workspace/a", "PATH=/workspace/b", "cp x a/git", ActionAsk},
		{"PATH=/workspace/a", "PATH=/workspace/b", "cp x b/git", ActionAsk},
		{"PATH=/workspace/bin/../t/:/usr/bin", "", "cp x t/git", ActionAsk},
		{"PATH=~/tools:/usr/bin", "", "cp x ~/tools/git", ActionAsk},
		{"PATH=$HOME/tools:/usr/bin", "", "cp x ~/tools/git", ActionAllow}, // literal, as in the container
		{"PATH=node_modules/.bin:/usr/bin", "", "cp x node_modules/.bin/git", ActionAsk},
		{"PATH=.:/usr/bin", "", "cp x git && git status", ActionAsk},
		{"PATH=/usr/bin:", "", "cp x git && git status", ActionAsk},
		{"HOME=/workspace/me", "", "cp x ~/.bashrc", ActionAsk},
		{"HOME=/workspace/me", "", "cp x me/.config/mise/config.toml", ActionAsk},
		{"HOME=/workspace/me", "", "cp $F me/ && git status", ActionAsk},
		{"HOME=/workspace/me", "", "cp x ~/go/bin/git", ActionAllow}, // PATH still has the default folders
		{"HOME=/workspace/me", "", "cp x /workspace/home/go/bin/git", ActionAsk},
		{"GOPATH=/workspace/gp", "", "cp x $GOPATH/../.git/config", ActionAsk},
		{"MISE_DATA_DIR=/workspace/m", "", "cp x m/installs/node/bin/node", ActionAsk},
		{"", "", "cp x bin/git && git status", ActionAllow},
	} {
		env := func(s string) map[string]string {
			if k, v, ok := strings.Cut(s, "="); ok {
				return map[string]string{k: v}
			}
			return nil
		}
		if d := judgeIn(t, c.cmd, "", env(c.pod), env(c.bot)); d.Action != c.want {
			t.Errorf("pod %q bot %q %q: %s (%s)", c.pod, c.bot, c.cmd, d.Action, d.Reason)
		}
	}
}

// TestUnknownOptionsNeverHideAWord: whatever unknown option stands wherever, a
// destination that asks by itself still asks.
func TestUnknownOptionsNeverHideAWord(t *testing.T) {
	for _, prog := range []string{"cp", "mv", "ln", "install", "tee", "patch"} {
		for _, opt := range []string{"-Q", "-Qd", "-dQ", "-tQ", "-Qt", "--debug", "--d", "--dir", "--t", "--unknown", "--unknown x", "--unknown=x", "-S.d", "-S.t", "-S d", "-gt", "-ot", "-md", "-é", "-", "--"} {
			for _, dest := range []string{"~/go/bin/git", ".git/config", "~/.gitconfig"} {
				for _, form := range []string{"%[1]s %[2]s x %[3]s", "%[1]s x %[2]s %[3]s", "%[1]s x %[3]s %[2]s"} {
					cmd := fmt.Sprintf(form, prog, opt, dest) + "; git status"
					if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAsk {
						t.Errorf("runs: %q", cmd)
					}
				}
			}
		}
	}
}

// TestManyFoldersAreReadFast: all combinations of these would take half a minute.
func TestManyFoldersAreReadFast(t *testing.T) {
	cds := ""
	for i := range 64 {
		cds += fmt.Sprintf("cd /w%d; ", i)
	}
	for _, cmd := range []string{
		cds + "cp " + strings.Repeat("a -t b -S c ", 95),
		"for i in 1; do " + cds + strings.Repeat("cp "+strings.Repeat("a -t b -S c ", 45)+";", 2) + "done",
		cds + strings.Repeat("cp --weird "+strings.Repeat("a/b ", 100)+"x; ", 3),
	} {
		at := time.Now()
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAsk || time.Since(at) > 2*time.Second {
			t.Errorf("%s after %s: %.80q", d.Action, time.Since(at), cmd)
		}
	}
}

func TestCloneName(t *testing.T) {
	for in, want := range map[string]string{
		"https://h/a/b.git": "b", "https://h/a/b/": "b", "https://h/a/b/.git": "b", "https://h/a/b/.git///": "b", "u@h:b.git": "b", "h:a/b": "b",
		"https://h:443/": "h", "https://u:p@h:443": "h", "ssh://u@.ssh:22/": ".ssh", "/w/b.bundle": "b.bundle", "https://h/b%2e": "", "https://h/.git": "h",
		"../x": "x", "..": "", ".": "", "": "", "https://h/a/b.git ": "b",
	} {
		if got := cloneName(staticWord(in)); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
