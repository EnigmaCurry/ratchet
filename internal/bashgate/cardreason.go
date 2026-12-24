package bashgate

import (
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/bashgate/cardtext"
)

// Everything the card says is a cardtext.Text: fixed sentences, with what comes
// from the command in quotes. It becomes a string only in the fields of Decision,
// CommandEvaluation and ParsedCommand (TestReasonsAreMadeInOnePlace).
var (
	say    = cardtext.Say
	word   = cardtext.Word
	number = cardtext.Number
	none   cardtext.Text
)

// progText names a program (or "git" with its subcommand) in a reason. Only
// names from the gate's own lists stand there without quotes.
func progText(prog string) cardtext.Text { return cardtext.Name(prog, knownNames) }

var knownNames = func() map[string]bool {
	m := map[string]bool{"sed": true, "gsed": true, "find": true, "scalar": true, "rm": true, "chmod": true, "touch": true, "awk": true, "ld.so": true}
	add := func(list string) {
		for _, name := range strings.Fields(list) {
			m[name] = true
		}
	}
	for _, b := range bashBuiltins {
		m[b] = true
	}
	for _, l := range alwaysOpaqueLists {
		add(l.names)
	}
	add(whitelistedInterpreters)
	for name := range programAliases {
		m[name] = true
	}
	for name := range likeRm {
		m[name] = true
	}
	for name := range fileWriters {
		m[name] = true
	}
	for name := range startingSubcommands {
		m[name] = true
	}
	for name := range commandTables {
		m[name] = true
	}
	for _, tables := range []map[string]optionAllowSpec{transportOptionAllowLists, outputOptionTables, cliGlobalFlagTables} {
		for name := range tables {
			m[name] = true
		}
	}
	for sub, spec := range gitSubcommandAllowLists {
		m["git "+sub] = true
		for action := range spec.actions {
			m["git "+sub+" "+action] = true
		}
	}
	for name := range aptTables {
		m[name] = true
	}
	for name := range optionFormTables {
		m[name] = true
	}
	for name := range hiddenSubcommands {
		m[name] = true
	}
	for _, name := range strings.Fields(lessPrograms) {
		m[name] = true
	}
	for name := range subcommandTables {
		m[name] = true
	}
	for _, table := range []map[string]string{writingSubcommands, hiddenSubcommands} {
		for name, subs := range table {
			for _, sub := range strings.Split(subs, ", ") {
				m[name+" "+sub] = true
			}
		}
	}
	for name, c := range settingsCommands {
		m[name] = true
		for _, subs := range []string{c.writes, c.config} {
			for _, sub := range strings.Split(subs, ", ") {
				m[name+" "+sub] = true
			}
		}
	}
	for _, name := range []string{"go", "go env -w", "go env -u", "cargo", "ed", "sponge"} {
		m[name] = true
	}
	return m
}()
