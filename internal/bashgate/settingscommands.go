package bashgate

import (
	"slices"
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
// The rules editor marks a rule such as `mise trust *`, which does not cover them
// (SETTINGS_COMMANDS in web/bash-approval.js, compared by a test).
// ---------------------------------------------------------------------------

// settingsCommand says which subcommands of a program change settings.
type settingsCommand struct {
	writes string // always, one or more words each
	bare   string // those of writes that only show something when nothing stands behind them
	some   string // those of writes of which other forms change nothing either, see changesNothing
	config string // unless what stands behind them only reads:
	reads  string // one of these words, and anything behind it
	name   bool   // or the name of one setting
	asks   bool   // without one of these words it reads answers from its input
	flags  string // options that change nothing, in front of these words
	values string // the same, with a value in the next word
	help   string // options that print the help and do nothing else, wherever they stand
}

const (
	helpOptions   = "-h --help"
	symfonyFlags  = "-q --quiet -v -vv -vvv --verbose -n --no-interaction --ansi --no-ansi --no-plugins"
	kubectlValues = "-n --namespace --context --cluster --user --kubeconfig -s --server --token --as --as-group --as-uid --certificate-authority --client-certificate --client-key " +
		"--request-timeout --tls-server-name --cache-dir --username --password -v --v -o --output"
)

// mise's names are from `mise usage` (2026.12.5).
var settingsCommands = map[string]settingsCommand{
	"pip": {config: "config", reads: "list get debug", help: helpOptions, flags: "--user --global --site -v --verbose -q --quiet --isolated --no-input --no-color"},
	"mise": {
		writes: "use, u, unuse, rm, remove, set, ev, env-vars, unset, trust, untrust, link, ln, global, local, l, generate, gen, g, bootstrap, bs, dotfiles, dot, sync, implode, vars, " +
			eachOf("plugins plugin plugin-list p", "install i a add link ln update up upgrade") + ", " + eachOf("tasks task t", "add edit set rm remove") + ", " +
			eachOf("backends backend backend-list b", "switch") + ", installs select, packslip forget",
		bare:   "set ev env-vars global local l vars",
		some:   "use u unuse rm remove trust vars",
		config: "config, cfg, toml, settings, alias, aliases, a, tool-alias, shell-alias", reads: "ls list get explain help", name: true,
		flags:  "-q --quiet -v --verbose -y --yes --debug --trace --raw --locked --silent -J --json --no-header --truncate --no-truncate --tracked-configs -a --all -l --local -T --toml --json-extended",
		values: "-C --cd -E --env -j --jobs --log-level -p --tool",
		help:   helpOptions,
	},
	"composer": {config: eachOf("con conf confi config", "") + ", " + eachOf(startsOf("global", 1), "con conf confi config"), name: true, help: helpOptions, // takes the beginning of a name
		flags: symfonyFlags + " --no-scripts --no-cache --profile -l --list -g --global --absolute --source", values: "-d --working-dir -f --file"},
	"poetry": {writes: "self add", config: "config", name: true, help: helpOptions, flags: symfonyFlags + " --no-cache --list --local", values: "-C --directory -P --project"},
	"pdm":    {writes: "plugin add, self add", config: "config", name: true, help: helpOptions, flags: "-l --local -q --quiet -v --verbose"},
	"bundle": {writes: eachOf(startsOf("plugin", 2), startsOf("install", 1)), config: "co, con, conf, confi, config", reads: "list get", name: true, help: helpOptions, // the same
		flags: "--local --global --parseable --no-color -V --verbose", values: "-r --retry"},
	"direnv": {writes: "allow, permit, grant, edit"},
	"rustup": {writes: "default, set, override set, override add, override unset, override remove, toolchain link", bare: "default", help: helpOptions},
	"asdf":   {writes: "set, global, local, plugin add, plugin update, plugin-add, plugin-update"},
	"gh":     {writes: "auth setup-git, auth login", help: "--help"}, // -h is the host
	"aws": {config: "configure", reads: "list get list-profiles help", asks: true, flags: "--debug --no-paginate --no-verify-ssl --no-sign-request --no-cli-pager",
		values: "--profile --region --output --query --endpoint-url --color --ca-bundle --cli-read-timeout --cli-connect-timeout --cli-binary-format"},
	"kubectl": {config: "config", reads: "view current-context get-contexts get-clusters get-users", help: helpOptions, flags: "--minify --raw --flatten --no-headers --insecure-skip-tls-verify", values: kubectlValues},
	"helm":    {writes: "plugin install, plugin add", help: helpOptions},
	"gem":     {config: strings.ReplaceAll(startsOf("sources", 2), " ", ", "), help: helpOptions, flags: "-l --list"},
	"crontab": {},
}

// eachOf has every command of first with every subcommand of second behind it.
func eachOf(first, second string) string {
	var all []string
	for _, f := range strings.Fields(first) {
		if second == "" {
			all = append(all, f)
		}
		for _, s := range strings.Fields(second) {
			all = append(all, f+" "+s)
		}
	}
	return strings.Join(all, ", ")
}

// startsOf has the beginnings of a name that some programs take for the whole.
func startsOf(name string, shortest int) string {
	var all []string
	for n := shortest; n <= len(name); n++ {
		all = append(all, name[:n])
	}
	return strings.Join(all, " ")
}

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
	case "crontab":
		if setsNoCrontab(words[1:]) {
			return none
		}
		return say("crontab, which sets commands that run later by themselves")
	case "kubectl":
		// Its options are known, so its subcommand is too.
		at := findCLISubcommandIndex(prog, words)
		if at < 0 || at >= len(words) {
			return none
		}
		words = words[at-1:]
	case "rustup":
		if len(words) > 1 && isFixedWord(words[1]) && strings.HasPrefix(words[1].text, "+") {
			words = words[1:] // rustup +nightly COMMAND
		}
	}
	c, ok := settingsCommands[prog]
	if !ok {
		return none
	}
	args := withoutCase(words[1:]) // composer takes CONFIG for config
	for _, subs := range []struct {
		names string
		reads func(sub string, args []parsedWord) bool
	}{{c.writes, c.changesNothing}, {c.config, func(_ string, args []parsedWord) bool { return c.onlyReads(args) }}} {
		if subs.names == "" {
			continue
		}
		for _, sub := range strings.Split(subs.names, ", ") {
			hit, reaches := reachesSubcommand(args, sub)
			if hit == "" {
				if reaches {
					return unsure
				}
				continue
			}
			// The first one can be the value of an option in front of it, so all are judged.
			last := sub[strings.LastIndexByte(sub, ' ')+1:]
			for i, w := range args {
				if w.text == last && !subs.reads(sub, args[i+1:]) {
					return changes(sub)
				}
			}
		}
	}
	return none
}

// withoutCase has the words that are not options in lower case.
func withoutCase(words []parsedWord) []parsedWord {
	low := slices.Clone(words)
	for i, w := range low {
		if !strings.HasPrefix(w.text, "-") {
			low[i].text = strings.ToLower(w.text)
		}
	}
	return low
}

// asksForHelp: directly behind a subcommand the option cannot be a value.
func (c settingsCommand) asksForHelp(args []parsedWord) bool {
	return len(args) > 0 && isFixedWord(args[0]) && hasField(c.help, args[0].text)
}

// changesNothing judges the words behind one of c.writes.
func (c settingsCommand) changesNothing(sub string, args []parsedWord) bool {
	switch {
	case c.asksForHelp(args), len(args) == 0 && hasField(c.bare, sub):
		return true
	case !hasField(c.some, sub): // mise alone has them
		return false
	case sub == "vars":
		return len(args) == 1 && hasField("ls list", args[0].text)
	case sub == "trust":
		return len(args) == 1 && args[0].text == "--show"
	}
	return onlyNamesTools(args)
}

const (
	miseUseFlags  = "-g --global -f --force -n --dry-run --dry-run-code --fuzzy --pin --no-prune -q --quiet -v --verbose -y --yes --raw --silent --locked"
	miseUseValues = "-j --jobs --minimum-release-age --remove -C --cd"
)

// splitMiseUse takes a word such as -gy or -j4 apart: -g -y, -j 4. A letter that is in
// neither list, such as p of --path, leaves the word as it is, so that it asks.
func splitMiseUse(word string) []string {
	if len(word) < 3 || word[0] != '-' || word[1] == '-' {
		return []string{word}
	}
	var options []string
	for i, letter := range word[1:] {
		option := "-" + string(letter)
		switch {
		case hasField(miseUseFlags+" -h", option):
			options = append(options, option)
		case hasField(miseUseValues, option):
			options = append(options, option)
			if value := word[i+2:]; value != "" {
				options = append(options, strings.TrimPrefix(value, "="))
			}
			return options
		default:
			return []string{word}
		}
	}
	return options
}

// onlyNamesTools is for `mise use` and `mise unuse`, which every bot is told to install
// tools with. `mise install` runs too, so naming a tool is no more than that. The rest
// asks: --path, --env and --override choose another file, --postinstall, --tool-option
// and [options] can hold a command, and TOOL@path:DIR runs what is in a folder.
// Behind options that are known, -h prints the help and nothing else happens.
func onlyNamesTools(words []parsedWord) bool {
	var args []string
	for _, w := range words {
		if !isFixedWord(w) {
			return false
		}
		args = append(args, splitMiseUse(w.text)...)
	}
	tools := 0
	for i := 0; i < len(args); i++ {
		tool := args[i]
		if strings.HasPrefix(tool, "-") {
			option, value, joined := strings.Cut(tool, "=")
			switch {
			case hasField(helpOptions, tool):
				return true
			case hasField(miseUseFlags, tool):
				continue
			case !hasField(miseUseValues, option):
				return false
			case !joined:
				if i++; i == len(args) || strings.HasPrefix(args[i], "-") {
					return false
				}
				value = args[i]
			}
			if option != "--remove" {
				continue
			}
			tool = value
		}
		if !startsAsName(tool) || strings.Contains(tool, "[") || strings.Contains(tool, "@path:") {
			return false
		}
		tools++
	}
	return tools > 0
}

// startsAsName is false for what could be a path, such as ./x.
func startsAsName(tool string) bool {
	return tool != "" && (tool[0] >= 'a' && tool[0] <= 'z' || tool[0] >= '0' && tool[0] <= '9')
}

// setsNoCrontab is for -l and -r, with -u USER or without.
func setsNoCrontab(args []parsedWord) bool {
	known := false
	for i := 0; i < len(args); i++ {
		switch {
		case !isFixedWord(args[i]):
			return false
		case args[i].text == "-u" && i+1 < len(args) && isFixedWord(args[i+1]):
			i++
		case args[i].text == "-l", args[i].text == "-r":
			known = true
		default:
			return false
		}
	}
	return known
}

// onlyReads judges the words behind one of c.config.
func (c settingsCommand) onlyReads(args []parsedWord) bool {
	if c.asksForHelp(args) || len(args) > 1 && isFixedWord(args[0]) && !strings.HasPrefix(args[0].text, "-") && c.asksForHelp(args[1:]) {
		return true // also as `config set --help`
	}
	names, value := 0, false
	for _, w := range args {
		if !isFixedWord(w) {
			return false
		}
		option, _, joined := strings.Cut(w.text, "=")
		switch {
		case value:
			if value = false; strings.HasPrefix(w.text, "-") {
				return false // composer config -f --editor: some read it as an option
			}
		case names == 0 && hasField(c.reads, w.text):
			return true
		case strings.HasPrefix(w.text, "-"):
			value = hasField(c.values, option) && !joined
			if !hasField(c.flags, option) && !hasField(c.values, option) {
				return false
			}
		case !c.name || names > 0 || strings.Contains(w.text, "="):
			return false
		default:
			names++
		}
	}
	return names > 0 || !c.asks
}
