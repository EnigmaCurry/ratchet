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
	long   string       // names; the beginning of one counts too
	words  bool         // -name and --name are the same, and there are no bundles
}

var optionFormTables = map[string]optionForms{
	"fd":           {kind: classStarter, short: "xX", valued: "dEteSocjC", long: "--exec --exec-batch"},
	"fdfind":       {kind: classStarter, short: "xX", valued: "dEteSocjC", long: "--exec --exec-batch"},
	"rg":           {kind: classStarter, long: "--pre --pre-glob --hostname-bin"},
	"tree":         {kind: classWriter, short: "oR"}, // -R writes 00Tree.html files
	"less":         {kind: classWriter, short: "oO", valued: "bDhjkpPtTxyz#\"", long: "--log-file --LOG-FILE"},
	"file":         {kind: classWriter, short: "C", valued: "mFefP", long: "--compile"},
	"inotifywait":  {kind: classWriter, short: "o", valued: "et", long: "--outfile"},
	"fsnotifywait": {kind: classWriter, short: "o", valued: "et", long: "--outfile"},
	"ab":           {kind: classWriter, short: "eg", valued: "nctsbTpuvxyzCHPAXBmZf"},
	"ss":           {kind: classWriter, short: "D", valued: "fAFN", long: "--diag"},
	"gprof":        {kind: classWriter, short: "s", valued: "AbCdeEfFIJkmnNOpPqQ", long: "--sum"},
	"journalctl":   {kind: classWriter, long: "--cursor-file"},
	"eslint":       {kind: classWriter, short: "o", valued: "cf", long: "--fix --output-file"},
	"setterm":      {kind: classWriter, long: "dump append", words: true},
	"ffprobe":      {kind: classWriter, long: "o report", words: true},
	"openssl": {kind: classWriter, words: true,
		long: "out keyout sess_out keylogfile outdir writerand CAcreateserial CAserial certsout certout cacertsout extracertsout chainout srvcertout newkey new"},
}

// find returns the first of the options in words, or "".
func (f optionForms) find(words []parsedWord) string {
	for _, w := range words[1:] {
		if len(w.text) < 2 || w.text[0] != '-' {
			continue
		}
		name, _, _ := strings.Cut(w.text, "=")
		switch {
		case f.words:
			if hasField(f.long, strings.TrimPrefix(name[1:], "-")) {
				return name
			}
		case strings.HasPrefix(name, "--"):
			for _, long := range strings.Fields(f.long) {
				if name == long || len(name) > 3 && strings.HasPrefix(long, name) {
					return name
				}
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
	"gh": "repo clone, release download, run download, gist clone",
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

// startsInSomeForm says why a command of one of these programs asks in any case.
func startsInSomeForm(prog string, words []parsedWord) cardtext.Text {
	if f, ok := optionFormTables[prog]; ok && f.kind == classStarter {
		if option := f.find(words); option != "" {
			return say("starts another program through %s with %s", progText(prog), word(option))
		}
	}
	switch prog {
	case "cargo":
		for _, w := range words[1:] {
			if w.text == "--" {
				break // what follows is for the program that cargo runs
			}
			if name, _, _ := strings.Cut(w.text, "="); len(name) > 3 && strings.HasPrefix("--config", name) {
				return say("uses cargo with %s, a setting that can name a program to run", word(name))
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
			return say("%s with %s, which writes files", progText(prog), word(option))
		}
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
	return say("uses ip in a form that is not a plain show or list, so it could change the network or start a program")
}

const (
	sqliteFlags  = "ascii bail batch box column csv echo header noheader help html ifexists json line list markdown nofollow noinit quote readonly safe stats table tabs version"
	sqliteValues = "cmd separator nullvalue newline screenwidth"
	sqliteDots   = "bail changes databases dbinfo dump echo eqp explain exit fullschema headers help import indexes mode nullvalue print quit schema separator show stats tables timeout timer version width"
)

var (
	sqliteDot     = regexp.MustCompile(`(?m)^\s*\.([A-Za-z0-9_-]*)`)
	sqliteWriting = regexp.MustCompile(`(?i)\b(writefile|edit|load_extension|attach|vacuum)\b`)
)

// checkSqlite accepts fixed SQL and the dot-commands that print.
func checkSqlite(args []parsedWord) cardtext.Text {
	operands, behind := 0, false
	for i, w := range args {
		if !isFixedWord(w) {
			return say("sqlite3 has a variable or wildcard (%s), which could be a command that starts a program; write it out", word(w.text))
		}
		if len(w.text) > 1 && w.text[0] == '-' && !behind {
			name := strings.TrimPrefix(w.text[1:], "-")
			switch {
			case name == "":
				behind = true
			case !hasField(sqliteFlags, name) && !hasField(sqliteValues, name):
				return say("%s is not on the gate's list for sqlite3", word(w.text))
			}
			continue
		}
		isValue := i > 0 && !behind && hasField(sqliteValues, strings.TrimLeft(args[i-1].text, "-")) && strings.HasPrefix(args[i-1].text, "-")
		if !isValue {
			if operands++; operands == 1 {
				continue // the file
			}
		}
		for _, m := range sqliteDot.FindAllStringSubmatch(w.text, -1) {
			if !hasField(sqliteDots, m[1]) || m[1] == "import" && strings.Contains(w.text, "|") {
				return say("uses the sqlite3 command %s, which is not on the gate's list of those that only print", word("."+m[1]))
			}
		}
		if m := sqliteWriting.FindString(w.text); m != "" {
			return say("has %s in the SQL for sqlite3, which can write another file or load code", word(m))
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
