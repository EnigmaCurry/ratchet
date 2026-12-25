package bashgate

import (
	"context"
	"math/rand"
	"path"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

var fileTools = []string{model.BashApprovalToolWriteFile, model.BashApprovalToolEditFile}

type fileWrite struct {
	tool, path, cwd string
	pod, bot        map[string]string
	human           bool
	mode            string
	rules           []model.BashApprovalRule
}

func judgeFile(t *testing.T, w fileWrite) Decision {
	t.Helper()
	if w.mode == "" {
		w.mode = model.BashApprovalModeRules
	}
	d, err := NewRuleEngine().Evaluate(context.Background(), EvalRequest{Tool: w.tool, Path: w.path, Cwd: w.cwd, HumanStarted: w.human, PodEnv: w.pod, BotEnv: w.bot,
		Policy: model.PodBashApprovalPolicy{Mode: w.mode, Rules: w.rules}})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func allowEach(patterns ...string) (rules []model.BashApprovalRule) {
	for _, p := range patterns {
		rules = append(rules, model.BashApprovalRule{Action: "allow", Pattern: p})
	}
	return rules
}

var protectedFiles = []string{
	"/workspace/home/.ssh/config", "/workspace/home/.ssh/authorized_keys", "/workspace/.git/config", "/workspace/repo/.git/hooks/pre-commit", "/workspace/repo/.git/info/attributes", "/workspace/repo/.gitmodules", "/workspace/home/.gitconfig",
	"/workspace/home/.npmrc", "/workspace/app/package.json", "/workspace/app/.npmrc", "/workspace/app/pyproject.toml", "/workspace/app/mise.toml", "/workspace/home/.docker/config.json", "/workspace/home/.kube/config", "/workspace/home/.cargo/config.toml",
	"/workspace/home/.bashrc", "/workspace/home/.profile", "/workspace/etc/bootstrap.sh", "/workspace/etc/services.toml", "/workspace/home/.local/bin/git", "/workspace/app/.envrc",
	"/workspace/a/../.git/config", "/workspace//home/./.ssh//config", "/workspace/a b/.git/config", "/workspace/it's/.git/config", "/workspace/a*/.git/config", "/workspace/$HOME/.git/config",
}

var ordinaryFiles = []string{
	"/workspace/main.go", "/workspace/README.md", "/workspace/app/src/index.ts", "/workspace/app/tsconfig.json", "/workspace/docs/git.md", "/workspace/.gitignore", "/workspace/.github/workflows/ci.yml", "/workspace/home/notes.txt", "/workspace/home/.config/myapp/a", "/workspace/a b/c d.txt", "/workspace/Makefile", "/workspace/HEAD", "/workspace/objects/x",
}

// TestFileToolsAskForControlFiles: both tools, in every mode and for every wake.
func TestFileToolsAskForControlFiles(t *testing.T) {
	for _, tool := range fileTools {
		for _, human := range []bool{true, false} {
			for _, mode := range []string{"off", "all", "rules"} {
				for _, p := range protectedFiles {
					d := judgeFile(t, fileWrite{tool: tool, path: p, human: human, mode: mode})
					if want := mode != "off"; (d.Action == ActionAsk) != want {
						t.Errorf("%s %s in mode %s: %s", tool, p, mode, d.Action)
					} else if mode == "all" {
						ruled := judgeFile(t, fileWrite{tool: tool, path: p, human: human, mode: mode, rules: allowEach("*", FileWriteCommand(tool, p))})
						if d.Opaque || d.CanAlwaysAllow || d.SuggestedAllowPattern != "" || d.Reason == "" || ruled.Action != ActionAsk {
							t.Errorf("%s %s in mode all: %+v, with a rule %s", tool, p, d, ruled.Action)
						}
					} else if want && (d.Opaque || !d.CanAlwaysAllow || !d.AllowPatternExactOnly || d.Reason == "" || strings.Contains(d.Reason, "No rule")) {
						t.Errorf("%s %s: %+v", tool, p, d)
					}
				}
				for _, p := range ordinaryFiles {
					if d := judgeFile(t, fileWrite{tool: tool, path: p, human: human, mode: mode}); d.Action != ActionAllow {
						t.Errorf("%s %s in mode %s: %s", tool, p, mode, d.Reason)
					}
				}
			}
			if d := judgeFile(t, fileWrite{tool: tool, path: "/workspace/a", human: human, mode: "new"}); d.Action != ActionAsk || !d.Opaque {
				t.Error("an unknown mode does not ask")
			}
		}
	}
}

// TestFileRules: what the card proposes allows this tool to write this file and nothing
// else, and no other rule allows it.
func TestFileRules(t *testing.T) {
	for _, tool := range fileTools {
		for i, p := range protectedFiles {
			rule := judgeFile(t, fileWrite{tool: tool, path: p}).SuggestedAllowPattern
			policy, err := InsertAllowRule(model.PodBashApprovalPolicy{Mode: "rules"}, rule, -1, AlwaysAllowComment)
			if err != nil {
				t.Fatalf("%s: %v", rule, err)
			}
			for _, human := range []bool{true, false} {
				if d := judgeFile(t, fileWrite{tool: tool, path: p, human: human, rules: policy.Rules}); d.Action != ActionAllow || d.MatchedRulePattern != rule {
					t.Errorf("%s does not allow it: %s", rule, d.Reason)
				}
			}
			other := protectedFiles[(i+1)%len(protectedFiles)]
			for _, w := range []fileWrite{{tool: tool, path: other}, {tool: tool, path: p + "x/.git/config"}, {tool: fileTools[0], path: p}, {tool: fileTools[1], path: p}, {tool: tool, path: p, pod: map[string]string{sshVariable: "ssh -F $X"}}} {
				if w.tool == tool && w.path == p && w.pod == nil {
					continue
				}
				w.rules = policy.Rules
				if d := judgeFile(t, w); d.Action != ActionAsk {
					t.Errorf("%s allows %s %s", rule, w.tool, w.path)
				}
			}
			// It does not count for a command, not even for a program of this name.
			if d, _ := NewRuleEngine().Evaluate(context.Background(), EvalRequest{Command: rule, Policy: policy}); d.Action != ActionAsk {
				t.Errorf("%s allows the command", rule)
			}
			old := []model.BashApprovalRule{{Action: "allow", Pattern: rule, Comment: legacyAlwaysAllowComment}, {Action: "ask", Pattern: rule}}
			if d := judgeFile(t, fileWrite{tool: tool, path: p, rules: old}); d.Action != ActionAsk {
				t.Errorf("an old or an ask rule allows %s", p)
			}
		}
		const p = "/workspace/home/.ssh/config"
		for _, pattern := range []string{"*", tool, tool + " *", tool + "*", tool + " /workspace/home/.ssh/*", tool + " /workspace/home/.ssh/confi?", tool + " /workspace/home/.ssh/confi[g]", tool + " ~/.ssh/config", tool + " /workspace/a/../home/.ssh/config", tool + " " + p + " x", "A=1 " + tool + " " + p, tool + " " + p + " > a", tool + " < " + p,
			tool + " '" + p + " '", "echo * > " + p, "echo x > " + p, "tee " + p, "bash " + p, "/" + tool + " " + p, "'" + tool + " " + p + "'", p, tool + " .ssh/config", tool + " " + p + "/"} {
			if d := judgeFile(t, fileWrite{tool: tool, path: p, human: true, rules: allowEach(pattern)}); d.Action != ActionAsk {
				t.Errorf("%q allows it", pattern)
			}
		}
	}
	// Where no rule can name the file none is proposed.
	for _, p := range []string{"~/.ssh/config", "home/.ssh/config", "/etc/gitconfig", "/proc/self/root/workspace/home/.ssh/config", "/workspace/" + strings.Repeat("a/", 300) + ".git/config", "", " ", "/dev/fd/3/a"} {
		if d := judgeFile(t, fileWrite{tool: "write_file", path: p, human: true}); d.Action != ActionAsk || !d.Opaque || d.CanAlwaysAllow || d.SuggestedAllowPattern != "" {
			t.Errorf("%q: %+v", p, d)
		}
	}
	// A program with the name of a tool is judged by the other rules as before.
	d, _ := NewRuleEngine().Evaluate(context.Background(), EvalRequest{Command: "write_file a", Policy: model.PodBashApprovalPolicy{Mode: "rules", Rules: allowEach("write_file *")}})
	if d.Action != ActionAllow {
		t.Error("write_file * does not count for a program")
	}
}

// sameAsRedirection compares a file tool with `echo x > PATH`, without rules.
func sameAsRedirection(t *testing.T, p, cwd string, pod, bot map[string]string) (asks bool) {
	t.Helper()
	word := "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
	if p == "~" {
		word = p
	} else if rest, ok := strings.CutPrefix(p, "~/"); ok {
		word = "~/'" + strings.ReplaceAll(rest, "'", `'\''`) + "'"
	}
	shell, err := NewRuleEngine().Evaluate(context.Background(), EvalRequest{Command: "echo x > " + word, Cwd: cwd, HumanStarted: true, PodEnv: pod, BotEnv: bot, Policy: model.PodBashApprovalPolicy{Mode: "rules"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range fileTools {
		for _, human := range []bool{true, false} {
			for _, mode := range []string{"rules", "all"} {
				if d := judgeFile(t, fileWrite{tool: tool, path: p, cwd: cwd, pod: pod, bot: bot, human: human, mode: mode}); d.Action != shell.Action {
					t.Errorf("%s %q in %q in mode %s: %s, but a redirection: %s (%s)", tool, p, cwd, mode, d.Action, shell.Action, shell.Reason)
				}
			}
		}
	}
	return shell.Action == ActionAsk
}

// fileCorpus is every path of the tables of this package, and the words of their commands.
func fileCorpus() []string {
	paths := append(append([]string{"", " ", ".", "..", "/", "~", "~x/.bashrc", "~+/a", `a\`, "a\nb", "a\tb", "a\rb", "a\x00b", "a\x1bb", "a\xffb", "a\u202eb", "-", "&1", "a;b", "$(x)", "`x`", "{a,b}", "*", "a?", "!x", "#x"}, protectedFiles...), ordinaryFiles...)
	for _, s := range controlPathSamples {
		s = strings.NewReplacer(`"`, "", "'", "", "${HOME}", "~", "$HOME", "~", "$PWD/", "").Replace(s)
		paths = append(paths, s)
	}
	for _, root := range []string{"/proc/self/root", "/proc/self/cwd", "/proc/thread-self/root", "/dev/fd/../root", "/proc/net/../root", "/proc/self/fd/3", "/dev/fd/3", "/dev/fd", "/dev", "/proc", "/proc/self", "/proc/self/root/..", "../dev/fd/..", "..", "/workspace/..", "/workspace/../proc/self/root", "/workspace/home", "/usr/local/bin", "/dev/shm", "/tmp"} {
		for _, file := range []string{"", "/a", "/git", "/.ssh/config", "/workspace/home/.ssh/config", "/workspace/a", "/../a", "/../.git/config", "/null", "/1", "/etc/x", "/usr/local/bin/git"} {
			paths = append(paths, root+file)
		}
	}
	return paths
}

// TestFileToolsAskAsRedirectionsDo: one decision for both, also with an Env of the owner.
func TestFileToolsAskAsRedirectionsDo(t *testing.T) {
	envs := []map[string]string{nil, {"HOME": "/workspace/h"}, {"PATH": "/workspace/tools:rel:/usr/bin"}, {"MISE_DATA_DIR": "/workspace/m"}, {sshVariable: "ssh -F /workspace/keys/cfg"}, {sshVariable: "ssh -F $X"}, {sshVariable: "ssh -F ~/keys/cfg -i keys/id"}}
	cwds := []string{"", "/workspace/repo/.git", "/workspace/home", "repo", "~/.ssh", "/proc/self/root", "/dev/fd", "/dev/fd/.."}
	paths := append(fileCorpus(), "/workspace/h/.bashrc", "/workspace/h/.ssh/config", "/workspace/tools/git", "/workspace/rel/git", "rel/git", "/workspace/m/x", "/workspace/keys/cfg", "keys/id", "~/keys/cfg")
	n, asks := 0, 0
	check := func(p, cwd string, env map[string]string) {
		n++
		pod, bot := env, map[string]string(nil)
		if n%2 == 0 {
			pod, bot = bot, pod
		}
		if sameAsRedirection(t, p, cwd, pod, bot) {
			asks++
		}
	}
	r := rand.New(rand.NewSource(rand.Int63()))
	few := testing.Short() || raceDetector // each path in each folder, with one Env
	for _, p := range paths {
		for _, cwd := range cwds {
			if few {
				check(p, cwd, envs[r.Intn(len(envs))])
				continue
			}
			for _, env := range envs {
				check(p, cwd, env)
			}
		}
	}
	// Paths put together from parts of those.
	var parts []string
	for _, p := range paths {
		parts = append(parts, strings.Split(p, "/")...)
	}
	made := 60000
	if few {
		made = 3000
	}
	starts := []string{"", "/", "/workspace/", "/workspace/home/", "~/", "/proc/self/root/", "/proc/self/cwd/", "/dev/fd/", "./", "../"}
	for range made {
		p := starts[r.Intn(len(starts))]
		for i := range 1 + r.Intn(4) {
			if i > 0 {
				p += "/"
			}
			p += parts[r.Intn(len(parts))]
		}
		check(p, cwds[r.Intn(len(cwds))], envs[r.Intn(len(envs))])
	}
	t.Logf("%d writes, %d ask", n, asks)
	if asks < n/10 || asks > n*9/10 {
		t.Error("the paths do not reach both cases")
	}
}

// TestFileToolsAskWithAFlaggedValue: every write asks, in the words of the gate, and no
// rule allows it.
func TestFileToolsAskWithAFlaggedValue(t *testing.T) {
	for _, v := range untoldSSHValues {
		env := map[string]string{sshVariable: v}
		for _, p := range append(append([]string(nil), ordinaryFiles...), protectedFiles...) {
			for i, tool := range fileTools {
				w := fileWrite{tool: tool, path: p, human: i == 0, rules: allowEach("*", tool+" *", FileWriteCommand(tool, p)), pod: env}
				if i == 1 {
					w.pod, w.bot = nil, env
				}
				if d := judgeFile(t, w); d.Action != ActionAsk || !d.Opaque || d.CanAlwaysAllow || d.SuggestedAllowPattern != "" {
					t.Errorf("%s %s with %q: %+v", tool, p, v, d)
				}
				w.mode = "all"
				if d := judgeFile(t, w); d.Action != ActionAsk || !d.Opaque || d.CanAlwaysAllow {
					t.Errorf("%s %s in mode all with %q: %+v", tool, p, v, d)
				}
			}
		}
		shell := judgeAllowed(t, "echo x > /workspace/main.go", env, nil).Reason
		if d := judgeFile(t, fileWrite{tool: "write_file", path: "/workspace/main.go", pod: env}); d.Reason != shell || !strings.Contains(d.Reason, sshVariable) {
			t.Errorf("%q instead of %q", d.Reason, shell)
		}
		if note := SSHWriteNote(env); !strings.Contains(note, "so does every write_file and edit_file") || strings.Contains(note, "file tools") {
			t.Errorf("the note is %q", note)
		}
	}
	for _, v := range toldSSHValues {
		if d := judgeFile(t, fileWrite{tool: "write_file", path: "/workspace/zz", pod: map[string]string{sshVariable: v}}); d.Action != ActionAllow {
			t.Errorf("%q: %s", v, d.Reason)
		}
	}
}

func TestFileWriteCommand(t *testing.T) {
	for file, want := range map[string]string{
		"/workspace/a/../.git/config": "write_file /workspace/.git/config", "/workspace/a b": "write_file '/workspace/a b'", "~/.bashrc": "write_file '~/.bashrc'", "a": "write_file a", "": "write_file ''",
	} {
		got := FileWriteCommand("write_file", file)
		if got != want {
			t.Errorf("%q: %s", file, got)
		}
		if tool, back, ok := parseFileRule(got); ok != strings.HasPrefix(file, "/workspace/") || ok && (tool != "write_file" || back != path.Clean(file)) {
			t.Errorf("%s is read as %q %q", got, tool, back)
		}
	}
}

// TestFileRuleNotes: the settings page says of a rule what the gate makes of it.
func TestFileRuleNotes(t *testing.T) {
	r := rand.New(rand.NewSource(rand.Int63()))
	parts := []string{"write_file", "write_file ", "edit_file ", "edit_file ", "/workspace/", "/workspace/a", "/", "a", ".", "..", " ", "\\", "\\ ", "'", "'a b'", "\"", "\"a\\\"b\"", "$'a\\'b'", "$'\\u00e9'", "$'\\uD800'", "$'\\u12", "$", "[", "]", "[a]", "[!]", "[]a]", "[\\]]", "*", "?", "~", "~/", "=", "A=1 ", ">", "&", "&>", "2>", "é", "\u00a0", "\u2028", "😀", "{a,b}"}
	var patterns []string
	for _, p := range append(append([]string(nil), protectedFiles...), ordinaryFiles...) {
		patterns = append(patterns, FileWriteCommand("write_file", p), FileWriteCommand("edit_file", p), "write_file "+p)
	}
	for range 20000 {
		p := []string{"write_file ", "edit_file ", "write_file /workspace/", "edit_file /workspace/", ""}[r.Intn(5)]
		for range r.Intn(5) {
			p += parts[r.Intn(len(parts))]
		}
		patterns = append(patterns, p)
	}
	counts := 0
	for i, note := range webTexts(t, "fileRuleNote", patterns) {
		tool, _, ok := parseFileRule(patterns[i])
		if ok != strings.HasPrefix(note, "Lets the tool "+tool+" ") || ok && tool == "" {
			t.Errorf("%q counts: %v, but the note is %q", patterns[i], ok, note)
		}
		if ok {
			counts++
		}
	}
	t.Logf("%d of %d rules count", counts, len(patterns))
	if counts < 500 {
		t.Error("too few rules count")
	}
}

// TestLinksCanBeMade holds what design.md says of links: ln asks, a checkout does not.
func TestLinksCanBeMade(t *testing.T) {
	for cmd, want := range map[string]Action{"ln -s /workspace/home/.ssh/config notes.txt": ActionAsk, "git checkout topic": ActionAllow, "git pull": ActionAllow, "python3 f.py": ActionAllow, "make": ActionAllow} {
		if d := presetAction(cmd, ""); d.Action != want {
			t.Errorf("%s: %s %s", cmd, d.Action, d.Reason)
		}
	}
}
