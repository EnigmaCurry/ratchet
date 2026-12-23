package bashgate

import (
	"bytes"
	"encoding/json"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// formCommandNames are the beginnings of commands that need an exact rule in some
// of their forms only.
func formCommandNames() []string {
	names := []string{"cargo", "ip", "kubectl", "sqlite3"}
	add := func(prog string) {
		names = append(names, prog)
		for alias, of := range programAliases {
			if of == prog {
				names = append(names, alias)
			}
		}
	}
	for prog := range outputOptionTables {
		add(prog)
	}
	for prog := range optionFormTables {
		add(prog)
	}
	for prog := range aptTables {
		add(prog)
	}
	for prog := range commandTables {
		add(prog)
	}
	names = slices.DeleteFunc(append(names, "curl"), func(prog string) bool { return prog != "curl" && fileWriters[prog] })
	slices.Sort(names)
	return slices.Compact(names)
}

// writerCommandNames are the beginnings of commands that need an exact rule in
// every form.
func writerCommandNames() []string {
	forms := formCommandNames()
	var names []string
	add := func(prog string) {
		names = append(names, prog)
		for alias, of := range programAliases {
			if of == prog {
				names = append(names, alias)
			}
		}
	}
	for prog := range fileWriters {
		add(prog)
	}
	for _, table := range []map[string]string{writingSubcommands, hiddenSubcommands} {
		for prog, subs := range table {
			for _, sub := range strings.Split(subs, ", ") {
				names = append(names, prog+" "+sub)
			}
		}
	}
	subs := []string{"clone", "init", "worktree", "submodule", "install", "cp", "get", "build", "test", "run", "logs", "apply", "x"}
	for sub := range gitSubcommandAllowLists {
		subs = append(subs, sub)
	}
	slices.Sort(subs)
	for _, sub := range slices.Compact(subs) {
		for _, prog := range []string{"git", "go", "cargo", "kubectl"} {
			if writesFiles(prog, []parsedWord{staticWord(prog), staticWord(sub)}) != none {
				names = append(names, prog+" "+sub)
				if prog == "git" {
					names = append(names, "hub "+sub)
				}
			}
		}
	}
	names = slices.DeleteFunc(names, func(name string) bool { return slices.Contains(forms, name) })
	slices.Sort(names)
	return slices.Compact(names)
}

// webNotes asks the rules editor's code which allow rules it marks as not covering
// commands that write files.
func webNotes(t *testing.T, patterns []string) []bool {
	t.Helper()
	return webNotesOf(t, "writerRuleNote", patterns)
}

// webNotesOf says for which allow rules a function of the rules editor has a note.
func webNotesOf(t *testing.T, function string, patterns []string) []bool {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	in, err := json.Marshal(patterns)
	if err != nil {
		t.Fatal(err)
	}
	module, err := filepath.Abs(filepath.Join("..", "..", "web", "bash-approval.js"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, "--input-type=module", "-e", `
import fs from "node:fs";
const note = (await import(process.argv[1]))[process.argv[2]];
const patterns = JSON.parse(fs.readFileSync(0, "utf8"));
console.log(JSON.stringify(patterns.map((pattern) => note({ action: "allow", pattern }) !== null)));`, module, function)
	cmd.Stdin = bytes.NewReader(in)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var marks []bool
	if err := json.Unmarshal(out, &marks); err != nil || len(marks) != len(patterns) {
		t.Fatalf("%v: %s", err, out)
	}
	return marks
}

// coversWriter reports whether an allow rule with a wildcard matches cmd, a
// command that can write files, for which the gate does not count it.
func coversWriter(cmd, pattern string) bool {
	p := ParseCommand(cmd)
	return !p.Opaque && len(p.Commands) == 1 && p.Commands[0].writes != none && hasRuleWildcard(pattern) && allowRuleMatches(p.Commands[0], pattern)
}

func targetOrVersion(prog string) bool {
	name, _ := usualName(prog)
	return name != prog
}

// TestWriterRulesParityWithWeb: the rules editor marks the allow rules that do
// not count for a command, and its lists are the gate's.
func TestWriterRulesParityWithWeb(t *testing.T) {
	js, err := os.ReadFile(filepath.Join("..", "..", "web", "bash-approval.js"))
	if err != nil {
		t.Fatal(err)
	}
	var spellings []string
	for _, spelling := range otherSpellings {
		spellings = append(spellings, spelling.String())
	}
	for name, want := range map[string][]string{"WRITER_COMMANDS": writerCommandNames(), "FORM_COMMANDS": formCommandNames(), "OTHER_SPELLINGS": spellings} {
		m := regexp.MustCompile(`(?s)export const ` + name + ` = Object\.freeze\((\[.*?\])\);`).FindSubmatch(js)
		if m == nil {
			t.Fatalf("no %s", name)
		}
		var got []string
		if err := json.Unmarshal(regexp.MustCompile(`,\s*\]`).ReplaceAll(m[1], []byte("]")), &got); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			wantJS, _ := json.Marshal(want)
			t.Errorf("%s must be\n%s", name, wantJS)
		}
	}

	raw, err := os.ReadFile(filepath.Join("testdata", "writer-rules.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	examples := append(slices.Clone(writerCommands), startingForms...)
	var patterns []string
	var marked []bool
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, "\t")
		patterns, marked = append(patterns, f[1]), append(marked, f[0] == "mark")
		if f[0] != "mark" {
			continue
		}
		examples = append(examples, f[2])
		if !coversWriter(f[2], f[1]) {
			t.Errorf("rule %q does not cover %q", f[1], f[2])
			continue
		}
		if d := engineAsks(t, NewRuleEngine(), f[2], true, model.BashApprovalRule{Action: "allow", Pattern: f[1]}); d.Action != ActionAsk {
			t.Errorf("rule %q lets %q run", f[1], f[2])
		}
		if d := engineAsks(t, NewRuleEngine(), f[2], true, model.BashApprovalRule{Action: "allow", Pattern: ProposeAllowPattern(ParseCommand(f[2]).Commands[0])}); d.Action != ActionAllow {
			t.Errorf("the exact rule does not let %q run: %s", f[2], d.Reason)
		}
	}
	for i, got := range webNotes(t, patterns) {
		if got != marked[i] {
			t.Errorf("rule %q: the editor marks it: %v", patterns[i], got)
		}
		for _, cmd := range examples {
			if coversWriter(cmd, patterns[i]) && !marked[i] {
				t.Errorf("rule %q covers %q", patterns[i], cmd)
			}
		}
	}

	// Rules made from commands: a wildcard for the end or for a part. One inside a
	// folder name of the program is left out, and one in a name with a target or a
	// version: `/usr/b*` and `gcc-a*` are not marked.
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	patterns = nil
	var from []string
	for range 20000 {
		cmd := examples[r.Intn(len(examples))]
		p := ParseCommand(cmd)
		if p.Opaque || len(p.Commands) != 1 {
			continue
		}
		exact := ProposeAllowPattern(p.Commands[0])
		if exact == "" {
			continue
		}
		start := strings.LastIndex(strings.SplitN(exact, " ", 2)[0], "/") + 1
		if prog := p.Commands[0].Program; !fileWriters[prog] && programAliases[prog] == "" && targetOrVersion(prog) {
			start = strings.Index(exact, " ") + 1
		}
		at := start + r.Intn(len(exact)-start+1)
		end := at + r.Intn(len(exact)-at+1)
		pattern := exact[:at] + "*"
		if r.Intn(2) == 0 {
			pattern += exact[end:]
		} else if r.Intn(3) == 0 && at < len(exact) {
			pattern = exact[:at] + "?" + exact[at+1:]
		}
		if coversWriter(cmd, pattern) {
			patterns, from = append(patterns, pattern), append(from, cmd)
		}
	}
	if len(patterns) < 1000 {
		t.Errorf("only %d rules made", len(patterns))
	}
	for i, got := range webNotes(t, patterns) {
		if !got {
			t.Errorf("rule %q covers %q, but the editor does not mark it", patterns[i], from[i])
		}
	}
	t.Logf("%d made rules", len(patterns))
}
