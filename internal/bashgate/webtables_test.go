package bashgate

import (
	"encoding/json"
	"maps"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// The rules editor (web/bash-approval.js) reads the words of an allow rule with the
// gate's own tables. The functions here make them, and TestTablesParityWithWeb
// compares: when it fails, it says what the constant must be.

// webOptions is an optionAllowSpec for the editor.
type webOptions struct {
	None        string `json:"none,omitempty"`
	Value       string `json:"value,omitempty"`
	Optional    string `json:"optional,omitempty"`
	Check       string `json:"check,omitempty"` // options whose value is read too
	Needs       string `json:"needs,omitempty"` // operandsNeedOpt
	Strict      bool   `json:"strict,omitempty"`
	Repo        bool   `json:"repo,omitempty"`
	NoOperands  bool   `json:"noOperands,omitempty"`
	LegacyFirst bool   `json:"legacyFirst,omitempty"`
	CountDash   bool   `json:"countDash,omitempty"`
	StopAfter   int    `json:"stopAfter,omitempty"`
}

func webOptionsOf(s optionAllowSpec) webOptions {
	names := map[optArity][]string{}
	for _, r := range s.rules {
		names[r.arity] = append(names[r.arity], strings.Fields(r.names)...)
	}
	return webOptions{
		None: strings.Join(names[argNone], " "), Value: strings.Join(names[argRequired], " "), Optional: strings.Join(names[argOptional], " "),
		Check: strings.Join(slices.Sorted(maps.Keys(s.checkValue)), " "), Needs: strings.Join(s.operandsNeedOpt, " "),
		Strict: s.strictOperands, Repo: s.repoOperand, NoOperands: s.noOperands, LegacyFirst: s.legacyFirst, CountDash: s.allowCountDash, StopAfter: s.stopAfterPos,
	}
}

// webOptionTables: a program, `git SUBCOMMAND` or `git SUBCOMMAND ACTION`.
func webOptionTables() map[string]webOptions {
	tables := map[string]webOptions{}
	for prog, s := range transportOptionAllowLists {
		tables[prog] = webOptionsOf(s)
	}
	for sub, s := range gitSubcommandAllowLists {
		if s.bare != nil {
			tables["git "+sub] = webOptionsOf(*s.bare)
		}
		for action, spec := range s.actions {
			tables["git "+sub+" "+action] = webOptionsOf(spec)
		}
	}
	return tables
}

func webGlobalOptions() map[string]webOptions {
	tables := map[string]webOptions{}
	for prog, s := range cliGlobalFlagTables {
		tables[prog] = webOptionsOf(s)
	}
	return tables
}

func webCommandTables() map[string]map[string]string {
	tables := map[string]map[string]string{}
	for prog, t := range commandTables {
		tables[prog] = map[string]string{"flags": t.flags, "values": t.values, "subs": t.subs, "scripts": t.scripts}
	}
	return tables
}

type webSettings struct {
	Writes string `json:"writes,omitempty"`
	Bare   string `json:"bare,omitempty"`
	Some   string `json:"some,omitempty"`
	Config string `json:"config,omitempty"`
	Reads  string `json:"reads,omitempty"`
	Name   bool   `json:"name,omitempty"`
	Flags  string `json:"flags,omitempty"`
	Values string `json:"values,omitempty"`
	Help   string `json:"help,omitempty"`
}

// webSettingsCommands leaves out kubectl and crontab, which are in formCommandNames.
func webSettingsCommands() map[string]webSettings {
	tables := map[string]webSettings{"go": {Writes: "env", Some: "env"}} // changesSettings reads it by itself
	for prog, c := range settingsCommands {
		if prog != "kubectl" && prog != "crontab" {
			tables[prog] = webSettings{c.writes, c.bare, c.some, c.config, c.reads, c.name, c.flags, c.values, c.help}
		}
	}
	return tables
}

func TestTablesParityWithWeb(t *testing.T) {
	interpreters := map[string]string{"all": whitelistedInterpreters, "withCommands": strings.Join(slices.Sorted(maps.Keys(subcommandInterpreters)), " ")}
	var folders []string
	for _, dir := range model.PodPathDirs {
		if !strings.HasPrefix(dir, model.PodHome+"/") {
			folders = append(folders, dir+"/")
		}
	}
	schemes := slices.Sorted(maps.Keys(gitURLSchemes))
	for name, want := range map[string]any{
		"OPTION_TABLES": webOptionTables(), "GLOBAL_OPTIONS": webGlobalOptions(), "COMMAND_TABLES": webCommandTables(), "SETTINGS_COMMANDS": webSettingsCommands(),
		"PROGRAM_ALIASES": programAliases, "INTERPRETERS": interpreters, "GIT_URL_SCHEMES": schemes, "PROGRAM_FOLDERS": folders, "VERSIONED_INTERPRETER": versionedInterpreter.String(),
	} {
		got := reflect.New(reflect.TypeOf(want))
		jsConstant(t, name, got.Interface())
		if !reflect.DeepEqual(got.Elem().Interface(), want) {
			out, _ := json.Marshal(want)
			t.Errorf("%s must be\n%s", name, out)
		}
	}
}

// webVocabulary has the words of these tables.
func webVocabulary() []string {
	words := strings.Fields("ext::x https://h/x h:a ./a.b '-x' '-m x' true 1 @a user.name")
	for key, t := range webOptionTables() {
		words = append(words, strings.Fields(key+" "+t.None+" "+t.Value+" "+t.Optional)...)
	}
	for _, t := range webGlobalOptions() {
		words = append(words, strings.Fields(t.None+" "+t.Value+" "+t.Optional)...)
	}
	for _, t := range commandTables {
		words = append(words, strings.Fields(t.flags+" "+t.values+" "+t.subs)...)
	}
	return words
}

// webTabledPrograms are the programs whose words the editor reads with these tables.
func webTabledPrograms() []string {
	progs := strings.Fields(whitelistedInterpreters)
	progs = slices.AppendSeq(progs, maps.Keys(transportOptionAllowLists))
	progs = slices.AppendSeq(progs, maps.Keys(cliGlobalFlagTables))
	progs = slices.AppendSeq(progs, maps.Keys(commandTables))
	slices.Sort(progs)
	return progs
}

// TestCutGitSubcommands: a rule cut off inside a subcommand of git is marked where, and
// only where, no subcommand that begins so can run.
func TestCutGitSubcommands(t *testing.T) {
	paths := map[string]string{ // what git has, and git stash and the like
		"": `add am annotate apply archive bisect blame branch bundle cat-file check-ignore checkout cherry cherry-pick clean clone commit config describe diff
			difftool fetch filter-branch format-patch fsck gc grep help init lfs log ls-files ls-remote ls-tree merge mergetool mv notes prune pull push range-diff
			rebase reflog remote repack replace request-pull reset restore rev-list rev-parse revert rm send-email shortlog show show-ref sparse-checkout stash
			status submodule svn switch symbolic-ref tag update-index var verify-commit version whatchanged worktree write-tree`,
		"stash":    "apply branch clear create drop list pop push save show store",
		"remote":   "add get-url prune remove rename rm set-branches set-head set-url show update",
		"worktree": "add list lock move prune remove repair unlock",
		// Below: the first word behind them, an option or not.
		"branch":        "-d -D --delete -m --move -c --copy -f --force -l --list -a --all -r --remotes -v -vv -lv -ld --verbose --show-current --no-color --merged --contains dev main",
		"tag":           "-d --delete -a --annotate -s --sign -m -f --force -l --list -n5 --sort=x --contains v1 dev",
		"config":        "--get --get-all --get-regexp -l --list --global --local --system --unset --add --edit -e set user.name core.pager",
		"-C d branch":   "-d dev -l",
		"config --get":  "user.name --global -l",
		"branch -l":     "dev -d --all",
		"stash -q":      "a -m",
		"stash push":    "a -m -u --quiet --include-untracked",
		"stash list":    "a --oneline -p",
		"worktree list": "a --porcelain -v -z",
	}
	var rules []string
	var asks []bool
	for path, words := range paths {
		cuts := map[string]bool{"xx": true, "zq-": true}
		for _, w := range strings.Fields(words) {
			for i := 1; i <= len(w); i++ {
				cuts[w[:i]] = true
			}
		}
		for cut := range cuts {
			all := true
			for _, w := range append(strings.Fields(words), cut, cut+"x") {
				if !strings.HasPrefix(w, cut) {
					continue
				}
				for _, tail := range []string{"", " a", " -v", " --list", " -l", " -q", " --", " a b", " list", " --oneline", " https://h/x", " -m x", " --get a", " origin", " -p"} {
					all = all && ParseCommand(strings.Join(strings.Fields("git "+path+" "+w), " ")+tail).Opaque
				}
			}
			rules, asks = append(rules, strings.Join(strings.Fields("git "+path+" "+cut), " ")+"*"), append(asks, all)
		}
	}
	marked := 0
	for i, note := range webTexts(t, "noEffectRuleNote", rules) {
		if (note != "") != asks[i] {
			t.Errorf("rule %q: every command asks: %v, note %q", rules[i], asks[i], note)
		}
		if note != "" {
			marked++
		}
	}
	t.Logf("%d of %d rules marked", marked, len(rules))
}

// unmarkedOnPurpose are the programs whose asking rules the editor does not mark: it has
// no reader for the script of sed, the tests of find and those of test and [.
const unmarkedOnPurpose = "sed gsed find gfind test ["

// TestEveryAskingRuleIsMarked looks for allow rules that can never free anything, by
// trying: PREFIX * where the prefix asks with every ending, and PREFIX alone where it
// asks. The editor must mark each. Left out: unmarkedOnPurpose, and rules whose wildcard
// is glued to the word that decides (`npm ex*`), of which it reads only whole words but
// for git (TestCutGitSubcommands).
// (That no mark is wrong is in TestZZMarkFuzz and TestNoEffectRulesParityWithWeb.)
func TestEveryAskingRuleIsMarked(t *testing.T) {
	t.Parallel()
	common := strings.Fields("-- - '' a a.b ./a -a -b -c -d -e -f -g -h -i -l -m -n -o -p -q -r -s -t -u -v -x -C -D -E -M -O -P -R -S -V -vv -lh --help --version --verbose --quiet --all --list --get --bogus --bogus=a -5 HEAD x=1 user.name https://h/x ext::x h:a true 1 @a run env config --get-all --global")
	common = append(common, "'-m x'", "'a b'")
	tables := webOptionTables()
	vocab := map[string][]string{}
	add := func(prog string, lists ...string) {
		for _, list := range lists {
			vocab[prog] = append(vocab[prog], strings.Fields(strings.ReplaceAll(list, ",", ""))...)
		}
	}
	for key, table := range tables {
		words := strings.Fields(key)
		add(words[0], strings.Join(words[1:], " "), table.None, table.Value, table.Optional)
	}
	for prog, table := range webGlobalOptions() {
		add(prog, table.None, table.Value, table.Optional)
	}
	for prog, table := range commandTables {
		add(prog, table.flags, table.values, table.subs, harmlessScripts)
	}
	for prog, subs := range startingSubcommands {
		add(prog, subs)
	}
	for _, prog := range strings.Fields(whitelistedInterpreters + " exit return printf echo cd true ls make git-lfs scalar npx env docker podman gh go cargo rg fd cp ed crontab apt curl perl5.40-x86_64-linux-gnu cpan5.40-x86_64-linux-gnu cpan python3.13") {
		add(prog, "")
	}
	for alias, prog := range programAliases {
		vocab[alias] = append(vocab[alias], vocab[prog]...)
	}
	for _, prog := range strings.Fields(unmarkedOnPurpose) {
		delete(vocab, prog)
	}

	asks := func(cmd string) bool { return ParseCommand(cmd).Opaque }
	always := func(prefix string, words []string) bool {
		for _, w := range words {
			if !asks(prefix + " " + w) {
				return false
			}
		}
		for _, w := range words {
			for _, v := range []string{"a", "./a.b", "-l"} {
				if !asks(prefix + " " + w + " " + v) {
					return false
				}
			}
		}
		return true
	}
	rounds := 20000
	if testing.Short() {
		rounds = 6000
	}
	var prefixes []string
	progs := slices.Sorted(maps.Keys(vocab))
	for _, prog := range progs {
		vocab[prog] = slices.Compact(slices.Sorted(slices.Values(append(vocab[prog], common...))))
		prefixes = append(prefixes, prog)
		for _, w := range vocab[prog] {
			prefixes = append(prefixes, prog+" "+w)
		}
	}
	for sub := range gitSubcommandAllowLists {
		for _, w := range vocab["git"] {
			prefixes = append(prefixes, "git "+sub+" "+w)
		}
	}
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	for range rounds {
		prog := progs[r.Intn(len(progs))]
		if r.Intn(3) == 0 {
			prog = "git"
		}
		prefix := prog
		for n := 2 + r.Intn(3); n > 0; n-- {
			w := vocab[prog][r.Intn(len(vocab[prog]))]
			if asks(prefix+" "+w) && r.Intn(4) > 0 {
				continue // most words ask at once
			}
			prefix += " " + w
		}
		prefixes = append(prefixes, prefix)
	}
	slices.Sort(prefixes)
	prefixes = slices.Compact(prefixes)
	least := 9000
	if testing.Short() || raceDetector {
		r.Shuffle(len(prefixes), func(i, j int) { prefixes[i], prefixes[j] = prefixes[j], prefixes[i] })
		prefixes, least = prefixes[:len(prefixes)/3], 3000
	}

	found := make([][]string, 4)
	var wg sync.WaitGroup
	for part := range found {
		wg.Go(func() {
			for i := part; i < len(prefixes); i += len(found) {
				prefix := prefixes[i]
				if asks(prefix) {
					found[part] = append(found[part], prefix)
				}
				if always(prefix, vocab[strings.Fields(prefix)[0]]) {
					found[part] = append(found[part], prefix+" *")
				}
			}
		})
	}
	wg.Wait()
	rules := slices.Concat(found...)
	unmarked := 0
	for i, marked := range webNotesOf(t, "noEffectRuleNote", rules) {
		if !marked {
			if unmarked++; unmarked <= 60 {
				t.Errorf("rule %q always asks, but the editor does not mark it", rules[i])
			}
		}
	}
	if len(rules) < least {
		t.Errorf("only %d rules", len(rules))
	}
	t.Logf("%d prefixes of %d programs, %d rules without effect, %d not marked", len(prefixes), len(progs), len(rules), unmarked)
}
