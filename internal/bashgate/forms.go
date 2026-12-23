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
// form runs. A word that can become more than one asks (manyWords). One in double
// quotes stays one word: `rg "$PATTERN"` and `less "$FILE"` are everyday, and that
// the variable could hold an option is a stated limit (docs/design.md).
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

// readsForms says that only named forms of prog ask, in these tables or in
// kubectlWrites. The other programs with a table ask on their own for a word that could be
// an option; docker, podman and gh, which have no options listed, only for one in the
// place of the subcommand.
func readsForms(prog string) bool {
	_, ok := optionFormTables[prog]
	return ok || prog == "cargo" || prog == "kubectl"
}

var unchecked = say("the gate does not check what that does")

// manyWords says that braces, a wildcard, or a variable or substitution outside of
// double quotes can put an option that is on a table in the place of a word:
// {--exec,touch}, [-]-exec, $X. Braces and wildcards behind a fixed start other than
// - only make names, and a leading * is everyday, so a file with the name of an
// option is a stated limit there (docs/design.md).
func manyWords(prog string, words []parsedWord) cardtext.Text {
	if !readsForms(prog) {
		return none
	}
	for _, w := range words[1:] {
		switch {
		case w.hasMultiWordParam:
			return say("%s with %s, which can become several words, also in double quotes, and one of them an option that starts a program or writes a file; %s. Write the words out", progText(prog), word(w.text), unchecked)
		case w.hasUnquotedExp:
			return say("%s with a variable or substitution (%s) that can become several words, also an option that starts a program or writes a file; %s. Write it in double quotes, then it stays one word", progText(prog), word(w.text), unchecked)
		case w.fixedStart:
		case w.hasBrace && (w.text == "" || strings.ContainsRune("-{$", rune(w.text[0]))):
			return say("%s with braces (%s) that can become an option that starts a program or writes a file; %s. Write the words out, or put quotes around them if the braces are meant as they stand", progText(prog), word(w.text), unchecked)
		case w.hasUnquotedGlob && strings.HasPrefix(w.text, "-"):
			return say("%s with a wildcard (%s) that can find a file with the name of an option that starts a program or writes a file; %s. Put quotes around it if it is meant as it stands, or write ./ in front of it for file names", progText(prog), word(w.text), unchecked)
		case w.hasUnquotedGlob && w.text != "" && strings.ContainsRune("[?", rune(w.text[0])):
			return say("%s with a wildcard (%s) that can find a file with the name of an option that starts a program or writes a file; %s. Write ./ in front of it for file names, or put quotes around it if it is meant as it stands", progText(prog), word(w.text), unchecked)
		}
	}
	return none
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

// sqliteOptions take no value and change only what is printed or how strict
// sqlite3 is. Every one was tried, with one dash and with two.
const sqliteOptions = "ascii bail batch box column csv echo header noheader help html ifexists json line list markdown nofollow noinit quote readonly safe stats table tabs version"

// A dot-command can start a program or write a file in too many ways to list
// (.shell, .output, .import "\174x" t), so none is read, and neither is a
// backslash. sqlite3 3.54 runs a file whose name ends in .sql or .txt, given as
// the database or as the SQL; the other endings are for other versions.
var (
	sqliteDot     = regexp.MustCompile(`(?m)^\s*\.`)
	sqliteWriting = regexp.MustCompile(`(?i)\b(readfile|writefile|zipfile|fts3_tokenizer|edit|load_extension|attach|vacuum)\b`)
	sqliteScript  = regexp.MustCompile(`(?i)\.(sql|txt|psql|ddl|dump|sh)$`)
	sqliteFile    = regexp.MustCompile(`^\S*\.\w+$`) // in the place of the SQL
)

// checkSqlite lets only sqlite3 [OPTIONS] DBFILE [SQL] pass, with options from the
// list and all of it fixed text.
func checkSqlite(args []parsedWord) cardtext.Text {
	operands := 0
	for _, w := range args {
		switch {
		case !isFixedWord(w):
			return say("sqlite3 with a variable or wildcard (%s), which could be a command that starts a program", word(w.text))
		case strings.HasPrefix(w.text, "-"):
			if name := strings.TrimPrefix(w.text[1:], "-"); !hasField(sqliteOptions, name) {
				return say("sqlite3 with %s, which is not on the gate's list of its options", word(w.text))
			}
			continue
		}
		switch operands++; {
		case operands == 1:
			if sqliteScript.MatchString(w.text) {
				return say("sqlite3 with %s as its database; it can run a file with such a name as a script", word(w.text))
			}
		case operands > 2:
			return say("sqlite3 with more than one word of SQL")
		case strings.Contains(w.text, `\`), sqliteDot.MatchString(w.text):
			return say("sqlite3 with a backslash or with a command that begins with a dot (%s), which can start a program; the table sqlite_schema tells what .tables and .schema do", word(w.text))
		case sqliteScript.MatchString(w.text), sqliteFile.MatchString(w.text):
			return say("sqlite3 with %s in the place of the SQL; it can run a file with such a name as a script", word(w.text))
		default:
			if m := sqliteWriting.FindString(w.text); m != "" {
				return say("sqlite3 with %s in the SQL, which can read or write another file or load code", word(m))
			}
		}
	}
	return none
}

// sqliteReadsStdin: without SQL among its words sqlite3 takes commands from there.
func sqliteReadsStdin(words []parsedWord) bool {
	n := 0
	for _, w := range words[1:] {
		if !strings.HasPrefix(w.text, "-") {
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
