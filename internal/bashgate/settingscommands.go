package bashgate

import (
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/bashgate/cardtext"
)

// ---------------------------------------------------------------------------
// Commands that write a settings file themselves
//
// `pip config set` writes the pip.conf that a redirection may not write unasked, and
// `mise trust` lets the mise.toml of a folder run code. They ask unless an exact rule
// covers the whole call. npm, pnpm, yarn and git ask for every form that writes
// their settings already (commandTables, checkGitConfigShape).
//
// The rules editor does not know these commands yet: its list WRITER_COMMANDS has to
// get them, so that it marks a rule such as `mise use *`, which does not cover them.
// ---------------------------------------------------------------------------

// settingsCommand says which subcommands of a program change settings.
type settingsCommand struct {
	writes string // always, one or more words each
	config string // unless what stands behind them only reads:
	reads  string // one of these words, and anything behind it
	name   bool   // or the name of one setting
	asks   bool   // without any word it reads answers from its input
}

var settingsCommands = map[string]settingsCommand{
	"pip": {config: "config", reads: "list get debug"},
	"mise": {
		writes: "use, u, set, unset, trust, link, ln, global, local, generate, gen, g, bootstrap, bs, dotfiles, dot, sync, implode, " +
			"plugins install, plugins i, plugins a, plugins add, plugins link, plugins ln, plugins update, plugins up, plugins upgrade, " +
			"plugin install, plugin i, plugin a, plugin add, plugin link, plugin ln, plugin update, plugin up, plugin upgrade, " +
			"p install, p i, p a, p add, p link, p ln, p update, p up, p upgrade, tasks add, tasks edit, tasks set, tasks rm, tasks remove, task add, task edit, task set, task rm, task remove, t add, t edit, t set, t rm, t remove",
		config: "config, cfg, toml, settings, alias, aliases, a, tool-alias, shell-alias", reads: "ls list get explain help", name: true,
	},
	"composer": {config: composerConfig(), name: true},
	"poetry":   {config: "config", name: true},
	"pdm":      {config: "config", name: true},
	"bundle":   {config: "con, conf, confi, config", reads: "list get", name: true}, // reads the beginning of a name
	"direnv":   {writes: "allow, permit, grant, edit"},
	"rustup":   {writes: "default, set, override set, override add, override unset, override remove, toolchain link"},
	"asdf":     {writes: "set, global, local, plugin add, plugin update, plugin-add, plugin-update"},
	"gh":       {writes: "auth setup-git, auth login"},
	"aws":      {config: "configure", reads: "list get list-profiles help", asks: true},
	"kubectl":  {config: "config", reads: "view current-context get-contexts get-clusters get-users"},
}

// composerConfig has the shortened names that composer takes.
func composerConfig() string {
	names := []string{"con", "conf", "confi", "config"}
	all := strings.Join(names, ", ")
	for n := 1; n <= len("global"); n++ {
		for _, name := range names {
			all += ", " + "global"[:n] + " " + name
		}
	}
	return all
}

// configReadOptions choose what `config` shows, or which file it reads.
const configReadOptions = "-l --list -g --global --local --user --site -J --json --no-header -h --help -v --verbose --minify --raw -o --output"

// changesSettings says how a command changes the settings of later ones, or "".
func changesSettings(prog string, words []parsedWord) cardtext.Text {
	changes := func(form string) cardtext.Text {
		return say("%s, which changes settings that decide what later commands do", progText(prog+" "+form))
	}
	unsure := say("%s with a variable or wildcard in the place of its subcommand, which could be one that changes settings", progText(prog))
	switch prog {
	case "ed", "sponge":
		return say("%s, which can write files", progText(prog))
	case "go":
		if sub, _ := reachesSubcommand(words[1:], "env"); sub == "" {
			return none
		}
		for _, w := range words[1:] {
			option, _, _ := strings.Cut(strings.TrimLeft(w.text, "-"), "=")
			switch {
			case !isFixedWord(w) && !cannotBeOption(w):
				return say("go env with a variable or wildcard (%s) that could be -w, which changes settings", word(w.text))
			case strings.HasPrefix(w.text, "-") && (option == "w" || option == "u"):
				return changes("env -" + option)
			}
		}
		return none
	case "kubectl":
		// Its options are known, so its subcommand is too.
		at := findCLISubcommandIndex(prog, words)
		if at < 0 || at >= len(words) {
			return none
		}
		words = words[at-1:]
	}
	c, ok := settingsCommands[prog]
	if !ok {
		return none
	}
	if c.writes != "" {
		if sub, reaches := reachesSubcommand(words[1:], c.writes); sub != "" {
			return changes(sub)
		} else if reaches {
			return unsure
		}
	}
	if c.config != "" {
		if sub, reaches := reachesSubcommand(words[1:], c.config); sub != "" {
			// The first one can be the value of an option in front of it, so all are judged.
			last := sub[strings.LastIndexByte(sub, ' ')+1:]
			for i, w := range words[1:] {
				if w.text == last && !c.onlyReads(words[i+2:]) {
					return changes(sub)
				}
			}
		} else if reaches {
			return unsure
		}
	}
	return none
}

// onlyReads judges the words behind `config`.
func (c settingsCommand) onlyReads(args []parsedWord) bool {
	names := 0
	for _, w := range args {
		if !isFixedWord(w) {
			return false
		}
		option, _, _ := strings.Cut(w.text, "=")
		switch {
		case names == 0 && hasField(c.reads, w.text):
			return true
		case strings.HasPrefix(w.text, "-"):
			if !hasField(configReadOptions, option) {
				return false
			}
		case !c.name || names > 0 || strings.Contains(w.text, "="):
			return false
		default:
			names++
		}
	}
	return len(args) > 0 || !c.asks
}
