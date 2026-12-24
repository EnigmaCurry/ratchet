package bashgate

import (
	"bytes"
	"encoding/json"
	"maps"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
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
	names := []string{"cargo", "crontab", "ip", "kubectl", "sqlite3", "xxd"}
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
	for _, prog := range strings.Fields(lessPrograms) {
		add(prog)
	}
	for prog := range subcommandTables {
		add(prog)
	}
	for prog := range commandTables {
		add(prog)
	}
	names = slices.DeleteFunc(append(names, "curl"), func(prog string) bool { return prog != "curl" && fileWriters[prog] })
	slices.Sort(names)
	return slices.Compact(names)
}

// formOptions are the options that make such a form.
func formOptions() map[string]string {
	options := map[string]string{"cargo": "--config"}
	for prog, f := range optionFormTables {
		var names []string
		for _, c := range f.short {
			names = append(names, "-"+string(c))
		}
		for _, long := range strings.Fields(f.long) {
			if f.single {
				names = append(names, "-"+long, "--"+long)
			} else {
				names = append(names, long)
			}
		}
		for _, name := range strings.Fields(f.exact) {
			names = append(names, "-"+name, "--"+name)
		}
		options[prog] = strings.Join(names, " ")
	}
	return options
}

// formReads are the forms that are none, for programs whose every other form is one.
func formReads() map[string]map[string]any {
	reads := map[string]map[string]any{"ip": {"flags": ipOptions, "values": "", "subs": ipObjects + " help", "actions": "show list lst sh ls help get"}}
	var flags []string
	for _, name := range strings.Fields(sqliteOptions) {
		flags = append(flags, "-"+name, "--"+name)
	}
	reads["sqlite3"] = map[string]any{"flags": strings.Join(flags, " "), "values": "", "subs": ""}
	for prog, table := range aptTables {
		reads[prog] = map[string]any{"flags": table.flags, "values": table.values, "subs": table.subs}
	}
	for _, prog := range strings.Fields(lessPrograms) {
		reads[prog] = map[string]any{"words": lessWords}
	}
	for prog, table := range subcommandTables {
		reads[prog] = map[string]any{"flags": table.flags, "values": table.values, "paths": table.subs, "letters": table.letters, "options": table.long}
		if table.own != nil {
			reads[prog]["own"] = table.own
		}
		for alias, of := range programAliases {
			if of == prog {
				reads[alias] = reads[prog]
			}
		}
	}
	return reads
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
	names = append(names, "ed", "sponge")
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
	marks := make([]bool, len(patterns))
	for i, note := range webTexts(t, function, patterns) {
		marks[i] = note != ""
	}
	return marks
}

// webTexts returns the notes themselves, "" for none.
func webTexts(t *testing.T, function string, patterns []string) []string {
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
console.log(JSON.stringify(patterns.map((pattern) => note({ action: "allow", pattern }) || "")));`, module, function)
	cmd.Stdin = bytes.NewReader(in)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var notes []string
	if err := json.Unmarshal(out, &notes); err != nil || len(notes) != len(patterns) {
		t.Fatalf("%v: %s", err, out)
	}
	return notes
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

	options, reads := map[string]string{}, map[string]map[string]any{}
	jsConstant(t, "FORM_OPTIONS", &options)
	jsConstant(t, "FORM_READS", &reads)
	if want := formOptions(); !reflect.DeepEqual(options, want) {
		out, _ := json.Marshal(want)
		t.Errorf("FORM_OPTIONS must be\n%s", out)
	}
	got, _ := json.Marshal(reads)
	if out, _ := json.Marshal(formReads()); string(got) != string(out) {
		t.Errorf("FORM_READS must be\n%s", out)
	}

	raw, err := os.ReadFile(filepath.Join("testdata", "writer-rules.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	examples := append(append(slices.Clone(writerCommands), startingForms...), settingsWrites...)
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
	// folder name of the program is left out, and in a name with a target or a version
	// one in front of the first dash or dot: `sub/b*` and `ll*` are not marked.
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
			start += strings.IndexAny(prog, "-.") + 1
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

// TestStrongRuleNote: of a program of which only some forms need an exact rule, the
// note that a wildcard rule does not apply at all stands only where that is so.
func TestStrongRuleNote(t *testing.T) {
	const strong, weak, broad = "Does not apply to commands", "Does not apply to every form", "Covers every command that begins like this"
	rows := map[string]string{
		"apt-get install *": strong, "apt-get -y install *": strong, "apt install *": strong, "apt -t x install *": strong, "apt *": weak, "apt list *": weak, "apt -t *": weak, "apt inst*": weak,
		"fd -x *": strong, "/usr/bin/fd . --exec *": strong, "fd . -x*": weak, "rg --pre=x *": strong, "rg foo *": weak, "openssl rand -out *": strong, "openssl x509 *": weak, "journalctl --rotate *": strong,
		"cargo --config *": strong, "cargo +nightly build --config=a *": strong, "cargo '' install *": weak, "cargo +nightly install *": strong, "cargo build *": weak, "ip link set *": strong, "ip -4 frob *": strong, "ip link *": weak, "ip link show *": weak, "ip route get *": weak,
		"sqlite3 -cmd *": strong, "sqlite3 -init *": strong, "sqlite3 a.db *": weak, "sqlite3 -csv *": weak, "npm test -- --watch *": strong, "npm test -- *": weak, "npm install *": weak, "cp *": strong, "docker run *": strong, "docker *": weak, "docker container *": weak, "docker container run *": strong, "docker --frob ps *": strong, "podman push *": strong, "docker ru*": weak, "docker ps *": weak, "podman ps --runtime *": strong, "docker logs -fn5 *": weak, "docker ps -aH *": strong, "podman-remote run *": strong, "less -N+x *": strong, "less *": weak, "less -N *": weak, "less -NRS -j5 -- +G *": weak, "less --Lesskey-src=f *": strong, "zless -N --cm x *": strong, "less '-N --cmd=x' *": strong, "less +x *": strong, "docker container ls --frob *": strong, "docker container ls -aH *": strong, "docker container ls -aq *": weak, "podman image ls --runtime ./x *": strong, "openssl cms *": strong, "openssl *": weak, "zless -o *": strong,
		"git s*": broad, "gh *": broad, "p*": broad, "ru*": broad, "com*": broad, "dir*": broad, "as*": broad, "do*": broad, "mise-1.2*": broad, "mise-*": broad, "gcc-a*": broad, "cp.r*": broad, "llvm-*": broad, "x86_64-linux-gnu-a*": broad, "/usr/bin*": broad, "kubectl +x cp *": weak, "set*": "Does not apply to set, whatever stands behind it", "*": broad, "npx*": "Does not apply to npx, whatever stands behind it", "bash*": "Does not apply to bash, whatever stands behind it",
	}
	var patterns []string
	for pattern := range rows {
		patterns = append(patterns, pattern)
	}
	for i, note := range webTexts(t, "writerRuleNote", patterns) {
		if !strings.HasPrefix(note, rows[patterns[i]]) {
			t.Errorf("%q: %q, want %q", patterns[i], note, rows[patterns[i]])
		}
	}

	// Commands that such a rule lets run on a timer.
	forms := map[string]bool{}
	vocab := []string{"a", "b.db", "x=1", "--", "-", "''", "-n", "-y", "-t", "--target-release=a", "help", "list", "install", "policy", "show", "get", "set", "link", "addr", "route", "netns", "exec", "test", "run", "build", "rand", "-hex", "'select 1'", ".tables", "-tlnp", "-csv", "--json", "-4", "-br", "-q", "'-x a'", "+x", "ps", "container", "ls", "x509", "--context", "version", "-aq", "-n5", "--format=x", "--runtime"}
	for _, prog := range formCommandNames() {
		if !strings.Contains(prog, " ") {
			forms[prog] = true
		}
	}
	for _, list := range formOptions() {
		vocab = append(vocab, strings.Fields(list)...)
	}
	for prog := range webSettingsCommands() {
		forms[prog] = true
	}
	for _, cmd := range append(slices.Clone(settingsWrites), settingsReads...) {
		vocab = append(vocab, strings.Fields(cmd)[1:]...)
	}
	progs := slices.Sorted(maps.Keys(forms))
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	rounds := 200000
	if testing.Short() {
		rounds = 40000
	}
	var made, from []string
	for range rounds {
		cmd := progs[r.Intn(len(progs))]
		for n := r.Intn(5); n >= 0; n-- {
			cmd += " " + vocab[r.Intn(len(vocab))]
		}
		p := ParseCommand(cmd)
		if p.Opaque || len(p.Commands) != 1 || p.Commands[0].writes != none {
			continue
		}
		exact := ProposeAllowPattern(p.Commands[0])
		at := r.Intn(len(exact) + 1)
		if pattern := exact[:at] + "*"; strings.Contains(pattern, " ") && allowRuleMatches(p.Commands[0], pattern) {
			made, from = append(made, pattern), append(from, cmd)
		}
	}
	for i, note := range webTexts(t, "writerRuleNote", made) {
		if strings.HasPrefix(note, strong) {
			t.Errorf("rule %q has the note that it does not apply, but it covers %q", made[i], from[i])
		}
	}
	if len(made) < 5000 {
		t.Errorf("only %d rules", len(made))
	}
	t.Logf("%d rules", len(made))
}
