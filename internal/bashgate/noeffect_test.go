package bashgate

import (
	"encoding/json"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// alwaysAskCommands are the commands that ask in every form, for the rules editor:
// PROGRAM, PROGRAM SUBCOMMAND or PROGRAM -OPTION.
func alwaysAskCommands() []string {
	names := []string{"scalar"}
	add := func(prog, rest string) {
		names = append(names, strings.TrimSpace(prog+" "+rest))
		for alias, of := range programAliases {
			if of == prog {
				names = append(names, strings.TrimSpace(alias+" "+rest))
			}
		}
	}
	for prog := range alwaysOpaquePrograms {
		add(prog, "")
	}
	for prog := range opaqueBashBuiltins {
		names = append(names, prog)
	}
	for prog, subs := range startingSubcommands {
		for _, sub := range strings.Split(subs, ", ") {
			add(prog, sub)
		}
	}
	for prog, f := range optionFormTables {
		if f.kind == classStarter {
			for _, c := range f.short {
				add(prog, "-"+string(c))
			}
			for _, long := range strings.Fields(f.long) {
				add(prog, long)
			}
		}
	}
	add("cargo", "--config")
	for _, option := range []string{"-exec", "-execdir", "-ok", "-okdir"} {
		add("find", option)
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// readFirstWords are the words that do not always ask behind a program.
func readFirstWords() map[string]string {
	words := map[string]string{}
	var git []string
	for sub, spec := range gitSubcommandAllowLists {
		if spec.bare != nil || len(spec.actions) > 0 {
			git = append(git, sub)
		}
	}
	slices.Sort(git)
	words["git"] = strings.Join(git, " ")
	words["hub"] = words["git"]
	for prog, table := range commandTables {
		words[prog] = table.subs
	}
	for _, prog := range strings.Fields(whitelistedInterpreters) {
		words[prog] = "--version -V --help"
	}
	return words
}

// jsConstant reads a constant of the rules editor.
func jsConstant(t *testing.T, name string, value any) {
	t.Helper()
	js, err := os.ReadFile(filepath.Join("..", "..", "web", "bash-approval.js"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?s)export const ` + name + ` = Object\.freeze\((.*?)\);\n`).FindSubmatch(js)
	if m == nil {
		t.Fatalf("no %s", name)
	}
	if err := json.Unmarshal(regexp.MustCompile(`,\s*([\]}])`).ReplaceAll(m[1], []byte("$1")), value); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// TestNoEffectRulesParityWithWeb: the rules editor marks the allow rules that can
// only match commands that ask in any case, and no others.
func TestNoEffectRulesParityWithWeb(t *testing.T) {
	var ask []string
	jsConstant(t, "ALWAYS_ASK_COMMANDS", &ask)
	if want := alwaysAskCommands(); !slices.Equal(ask, want) {
		out, _ := json.Marshal(want)
		t.Errorf("ALWAYS_ASK_COMMANDS must be\n%s", out)
	}
	read := map[string]string{}
	jsConstant(t, "READ_FIRST_WORDS", &read)
	if want := readFirstWords(); len(read) != len(want) || func() bool {
		for k, v := range want {
			if read[k] != v {
				return true
			}
		}
		return false
	}() {
		out, _ := json.Marshal(want)
		t.Errorf("READ_FIRST_WORDS must be\n%s", out)
	}

	// Everything on the list asks in every form, and its rules are marked.
	var marked []string
	for _, cmd := range append(alwaysAskCommands(), "git rebase", "git init", "git submodule", "git merge", "npm exec", "npm x", "pnpm dlx", "yarn dlx", "yarn exec", "apt install", "apt-get update", "python3 -c", "python3 -m", "python3.13 -m", "node -e", "node22 --eval", "perl -e",
		"/usr/bin/env", "./npx", "bash-5.3", "gtimeout", "uv --directory d run", "docker --context x run", "gh -R o/r alias", "cargo build --config", "fd . -x", "git reba", "FOO=1 npx", "'uv' \"run\"", "vim.basic") {
		if cmd != "git reba" {
			for _, end := range []string{"", " a", " --version x", " --help", " a.txt b"} {
				if p := ParseCommand(cmd + end); !p.Opaque {
					t.Errorf("%q does not always ask", cmd+end)
				}
			}
			marked = append(marked, cmd+" *", cmd+" a", cmd+" a* b")
		} else {
			marked = append(marked, cmd+"*")
		}
	}
	marked = append(marked, "uv run*", "docker run*", "mise exec*", "npx", "bash", "npm exec")
	for i, got := range webNotesOf(t, "noEffectRuleNote", marked) {
		if !got {
			t.Errorf("rule %q is not marked", marked[i])
		}
	}

	// A rule that covers a command which can run is not marked.
	raw, err := os.ReadFile(filepath.Join("testdata", "commands.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	commands := append(append([]string{}, readingForms...), writerCommands...)
	for _, line := range strings.Split(string(raw), "\n") {
		if f := strings.Split(line, "\t"); len(f) > 1 && !strings.HasPrefix(line, "#") {
			commands = append(commands, f[1])
		}
	}
	commands = append(commands, "git status", "npm run x", "npm install", "python3 a.py", "python3 --version", "node a.js", "docker builder prune", "docker ps", "mise env", "mise which x", "uv pip list", "bundle env", "bundle install", "gh auth status", "envsubst a", "python3-config --includes", "watchman x", "yarn build", "test -f a")
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	var free, from []string
	used := map[string]bool{}
	for range 20000 {
		cmd := commands[r.Intn(len(commands))]
		p := ParseCommand(cmd)
		if p.Opaque || len(p.Commands) == 0 {
			continue
		}
		c := p.Commands[r.Intn(len(p.Commands))]
		exact := ProposeAllowPattern(c)
		if exact == "" {
			continue
		}
		at := r.Intn(len(exact) + 1)
		pattern := []string{exact, exact[:at] + "*"}[min(r.Intn(8), 1)]
		if allowRuleMatches(c, pattern) {
			used[cmd] = true
			free, from = append(free, pattern), append(from, cmd)
		}
	}
	if len(free) < 5000 || len(used) < 200 {
		t.Errorf("only %d rules from %d commands", len(free), len(used))
	}
	for i, got := range webNotesOf(t, "noEffectRuleNote", free) {
		if got {
			t.Errorf("rule %q is marked, but it covers %q, which does not always ask", free[i], from[i])
		}
	}
	t.Logf("%d marked, %d free rules from %d commands", len(marked), len(free), len(used))
}
