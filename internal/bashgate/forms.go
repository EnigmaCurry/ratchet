package bashgate

import (
	"regexp"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/bashgate/cardtext"
)

// ---------------------------------------------------------------------------
// Programs that only read in most of their forms
//
// These lists name the forms that start a program or write a file; every other
// form runs. A word that is only known when it runs is not looked at, except
// where a subcommand belongs: `rg "$PATTERN"` and `less "$FILE"` are everyday, and
// that the variable could hold an option is a stated limit (docs/design.md).
// ---------------------------------------------------------------------------

// optionForms are options that make a program write or start something.
type optionForms struct {
	kind   programClass // classStarter or classWriter
	short  string       // letters, also in the middle of a bundle
	valued string       // letters whose value can be glued to them, which ends the bundle
	long   string       // names; every beginning of one counts too, down to one letter, whether the program takes it or not
	single bool         // -name and --name are the same, and there are no bundles
	starts bool         // single, and every option that begins like one counts, instead of every beginning of one
}

var optionFormTables = map[string]optionForms{
	"fd":           {kind: classStarter, short: "xX", valued: "dEteSocjC", long: "--exec --exec-batch"},
	"fdfind":       {kind: classStarter, short: "xX", valued: "dEteSocjC", long: "--exec --exec-batch"},
	"rg":           {kind: classStarter, long: "--pre --pre-glob --hostname-bin"},
	"tree":         {kind: classWriter, short: "oR", long: "--output"}, // -R writes 00Tree.html files
	"less":         {kind: classWriter, short: "oO", long: "--log-file --LOG-FILE"},
	"file":         {kind: classWriter, short: "C", valued: "mFefP", long: "--compile"},
	"inotifywait":  {kind: classWriter, short: "o", valued: "et", long: "--outfile"},
	"fsnotifywait": {kind: classWriter, short: "o", valued: "et", long: "--outfile"},
	"ab":           {kind: classWriter, short: "eg", valued: "nctsbTpuvxyzCHPAXBmZf"},
	"ss":           {kind: classWriter, short: "DK", valued: "fAFN", long: "--diag --kill"},
	"gprof":        {kind: classWriter, short: "s", valued: "AbCdeEfFIJkmnNOpPqQ", long: "--sum"},
	"journalctl":   {kind: classWriter, long: "--cursor-file --rotate --vacuum-size --vacuum-time --vacuum-files"},
	"eslint":       {kind: classWriter, short: "o", valued: "cf", long: "--fix --output-file"},
	"setterm":      {kind: classWriter, long: "dump append", single: true},
	"openssl": {kind: classWriter, single: true, starts: true,
		long: "out reqout respout keyout sess_out keylogfile writerand CAcreateserial CAserial certsout certout cacertsout extracertsout chainout srvcertout new secret config engine provider-path"},
}

func (f optionForms) has(name string) bool {
	for _, long := range strings.Fields(f.long) {
		if f.starts && strings.HasPrefix(name, long) || !f.starts && strings.HasPrefix(long, name) {
			return true
		}
	}
	return false
}

// find returns the first of the options in words, or "".
func (f optionForms) find(words []parsedWord) string {
	for _, w := range words[1:] {
		if len(w.text) < 2 || w.text[0] != '-' || w.text == "--" {
			continue
		}
		name, _, _ := strings.Cut(w.text, "=")
		switch {
		case f.single:
			if f.has(strings.TrimPrefix(name[1:], "-")) {
				return name
			}
		case strings.HasPrefix(name, "--"):
			if len(name) > 2 && f.has(name) {
				return name
			}
		default:
			for _, c := range w.text[1:] {
				if strings.ContainsRune(f.short, c) {
					return "-" + string(c)
				}
				if strings.ContainsRune(f.valued, c) {
					break
				}
			}
		}
	}
	return ""
}

// writingSubcommands of programs without another table.
var writingSubcommands = map[string]string{
	"gh":      "repo clone, release download, run download, gist clone",
	"openssl": "rehash, ca",
}

// reachesSubcommand returns which of the subcommands, one or more words each, a
// command has. Nobody reads the options in front of it, so behind one any word can
// be part of it, and a word that is not fixed can be any.
func reachesSubcommand(args []parsedWord, subs string) (sub string, sure bool) {
	unsure := false
next:
	for _, sub := range strings.Split(subs, ", ") {
		path, options := strings.Fields(sub), false
		for _, w := range args {
			switch {
			case !isFixedWord(w):
				unsure = true
				continue next
			case w.text == path[0]:
				if path = path[1:]; len(path) == 0 {
					return sub, true
				}
			case strings.HasPrefix(w.text, "-") && w.text != "-":
				options = true
			case !options && w.text != "" && w.text != "-":
				continue next // another subcommand
			}
		}
	}
	return "", unsure
}

// hiddenSubcommands are subcommands whose effect the gate cannot see. They ask
// unless an exact rule covers the whole call, like a command that writes files.
var hiddenSubcommands = map[string]string{
	"docker": containerCommands,
	"podman": containerCommands + ", kube play, play kube",
	"gh":     "extension, extensions, ext, alias, config set",
}

// startsInSomeForm says which form of these programs asks unless an exact rule
// covers the whole call, because it can start another program. For asksAlone.
func startsInSomeForm(prog string, words []parsedWord) cardtext.Text {
	if f, ok := optionFormTables[prog]; ok && f.kind == classStarter {
		if option := f.find(words); option != "" {
			return say("%s with %s, which starts another program", progText(prog), word(option))
		}
	}
	if subs, ok := hiddenSubcommands[prog]; ok {
		if sub, hit := reachesSubcommand(words[1:], subs); sub != "" {
			return say("%s, which can start another program or change files", progText(prog+" "+sub))
		} else if hit {
			return say("%s with a variable or wildcard in the place of its subcommand, which could be one that starts another program", progText(prog))
		}
	}
	if t, ok := commandTables[prog]; ok {
		_, option := t.unlisted(prog, words[1:])
		return option
	}
	switch prog {
	case "cargo":
		for _, w := range words[1:] {
			if w.text == "--" {
				break // what follows is for the program that cargo runs
			}
			if name, _, _ := strings.Cut(w.text, "="); len(name) > 2 && strings.HasPrefix("--config", name) {
				return say("cargo with %s, a setting that can name a program to run", word(name))
			}
		}
	case "ip":
		return checkIP(words[1:])
	case "sqlite3":
		return checkSqlite(words[1:])
	}
	return none
}

// writesInSomeForm is for writesFiles.
func writesInSomeForm(prog string, words []parsedWord) cardtext.Text {
	if f, ok := optionFormTables[prog]; ok && f.kind == classWriter {
		if option := f.find(words); option != "" {
			return say("%s with %s, which can write files or load settings or code", progText(prog), word(option))
		}
	}
	if table, ok := aptTables[prog]; ok {
		if unlisted, option := table.unlisted(prog, words[1:]); unlisted == none && option == none {
			return none
		}
		return say("%s in a form that is not on the gate's list of those that only read, so it can change the files of the system", progText(prog))
	}
	if subs, ok := writingSubcommands[prog]; ok {
		if sub, hit := reachesSubcommand(words[1:], subs); sub != "" {
			return say("%s, which writes files", progText(prog+" "+sub))
		} else if hit {
			return say("%s with a variable or wildcard in the place of its subcommand, which could be one that writes files", progText(prog))
		}
	}
	return none
}

const (
	ipOptions = "-4 -6 -s -stats -statistics -d -details -j -json -p -pretty -o -oneline -br -brief -c -color -h -human -r -resolve -t -timestamp -V -Version --version -help"
	ipObjects = "a ad addr address l link r ro rou route ru rule n neigh neighbor neighbour maddr mroute tunnel tunnels netns"
)

// checkIP accepts the forms of ip that show something. Its words can be shortened,
// and what a short one means depends on the object (`ip link s` is set), so only
// these spellings count.
func checkIP(args []parsedWord) cardtext.Text {
	for len(args) > 0 && isFixedWord(args[0]) && hasField(ipOptions, args[0].text) {
		args = args[1:]
	}
	switch {
	case len(args) == 0:
		return none
	case isFixedWord(args[0]) && args[0].text == "help":
		return none
	case isFixedWord(args[0]) && hasField(ipObjects, args[0].text):
		if len(args) == 1 || isFixedWord(args[1]) && hasField("show list lst sh ls help", args[1].text) ||
			isFixedWord(args[1]) && args[1].text == "get" && strings.HasPrefix(args[0].text, "ro") {
			return none
		}
	}
	return say("ip in a form that is not a plain show or list, so it could change the network or start a program")
}

const (
	sqliteFlags  = "ascii bail batch box column csv echo header noheader help html ifexists json line list markdown nofollow noinit quote readonly safe stats table tabs version"
	sqliteValues = "cmd separator nullvalue newline screenwidth"
)

// A dot-command can start a program or write a file in too many ways to list
// (.shell, .output, .import "\174x" t), so none is read, and neither is a
// backslash.
var (
	sqliteDot     = regexp.MustCompile(`(?m)^\s*\.`)
	sqliteWriting = regexp.MustCompile(`(?i)\b(readfile|writefile|zipfile|fts3_tokenizer|edit|load_extension|attach|vacuum)\b`)
)

// checkSqlite accepts fixed SQL.
func checkSqlite(args []parsedWord) cardtext.Text {
	operands, behind := 0, false
	for i, w := range args {
		if !isFixedWord(w) {
			return say("sqlite3 with a variable or wildcard (%s), which could be a command that starts a program", word(w.text))
		}
		isValue := i > 0 && !behind && strings.HasPrefix(args[i-1].text, "-") && hasField(sqliteValues, strings.TrimLeft(args[i-1].text, "-"))
		isOption := !behind && !isValue && len(w.text) > 1 && w.text[0] == '-'
		if !isValue && !isOption {
			operands++
		}
		isFile := operands == 1 && !isValue && !isOption
		if strings.Contains(w.text, `\`) || sqliteDot.MatchString(w.text) && !(isFile && (strings.HasPrefix(w.text, "./") || strings.HasPrefix(w.text, "../"))) {
			return say("sqlite3 with a command that begins with a dot, or a backslash (%s), which can start a program; the table sqlite_schema tells what .tables and .schema do", word(w.text))
		}
		if m := sqliteWriting.FindString(w.text); m != "" && !isFile {
			return say("sqlite3 with %s in the SQL, which can read or write another file or load code", word(m))
		}
		if isOption {
			switch name := strings.TrimPrefix(w.text[1:], "-"); {
			case name == "":
				behind = true
			case !hasField(sqliteFlags, name) && !hasField(sqliteValues, name):
				return say("sqlite3 with %s, which is not on the gate's list of its options", word(w.text))
			}
		}
	}
	return none
}

// sqliteReadsStdin: without SQL among its words sqlite3 takes commands from there.
func sqliteReadsStdin(words []parsedWord) bool {
	n := 0
	for i, w := range words[1:] {
		if !strings.HasPrefix(w.text, "-") && !(i > 0 && hasField(sqliteValues, strings.TrimLeft(words[i].text, "-"))) {
			n++
		}
	}
	return n < 2
}

// kubectlWrites is for the words behind the subcommand.
func kubectlWrites(sub string, rest []parsedWord) cardtext.Text {
	for i, w := range rest {
		name, value, joined := strings.Cut(w.text, "=")
		if !joined && i+1 < len(rest) {
			value = rest[i+1].text
		}
		switch {
		case name == "--profile" && value != "none", name == "--profile-output",
			sub == "cluster-info" && name == "--output-directory" && value != "-",
			sub == "kustomize" && (name == "--output" || strings.HasPrefix(name, "-o")):
			return say("kubectl %s with %s, which writes files", word(sub), word(name))
		}
	}
	return none
}
