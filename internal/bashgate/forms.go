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
	exact  string       // names of which only the whole one counts
}

// lessPrograms are less, less under another name, and scripts that hand it their words.
const lessPrograms = "less pager zless bzless xzless lzless lz4less zstless zstdless"

// lessWords is what may begin with - or + for less, as a whole word. less takes the
// name of an option in capitals and shortened, and several options from one word
// ('-N --Lesskey-src=f'), so nothing else is read: options that take a file (-o, -k,
// -T), a command (--cmd, +!x), a pattern or a text (-p, -P, -t, -D) or open devices
// (-f) ask, and so does every one that is not here. The rules editor has a copy.
const lessWords = `^(?:--?` + // the input, the end of the options
	`|-[aeEFgGiIJKLmMnNqQrRsSVwWX]+` + // how to search, show, number, ring, highlight, quit; -L turns LESSOPEN off
	`|-[bhjxyz]-?[0-9]+` + // a number of buffers, lines or columns
	`|--(?:chop-long-lines|help|ignore-case|line-numbers|no-init|no-lessopen|quit-at-eof|quit-if-one-screen|squeeze-blank-lines|status-column|use-color|version|wordwrap)` +
	`|\+\+?(?:[0-9]+[gG%]?|[GF]))$` // a place in the file

var lessWord = regexp.MustCompile(lessWords)

// checkLess is for writesInSomeForm.
func checkLess(prog string, args []parsedWord) cardtext.Text {
	for _, w := range args {
		if w.text != "" && strings.ContainsRune("+-", rune(w.text[0])) && !lessWord.MatchString(w.text) {
			return say("%s with %s, which is not on the gate's list of its options that only choose what is shown, so it could start a program or write files", progText(prog), word(w.text))
		}
	}
	return none
}

var (
	xxdOption      = regexp.MustCompile(`^-(?:[abCdeEhiprtuv]|ps|plain|[cglos][0-9]+)$`)
	xxdValueOption = regexp.MustCompile(`^-[cglnosR]$`)
)

// checkXXD is for writesInSomeForm: xxd IN OUT writes OUT, and behind IN it reads no
// options (xxd a -p writes -p).
func checkXXD(args []parsedWord) cardtext.Text {
	isValue := false
	for i, w := range args {
		switch {
		case !isFixedWord(w):
			return say("xxd with a variable or wildcard (%s) that could make it write files", word(w.text))
		case isValue:
			isValue = false
		case xxdValueOption.MatchString(w.text):
			isValue = true
		case xxdOption.MatchString(w.text):
		case strings.HasPrefix(w.text, "-") && w.text != "-":
			return say("xxd with %s, which is not on the gate's list of options that write no files", word(w.text))
		case i+1 < len(args):
			return say("xxd with two file names, which writes files")
		}
	}
	return none
}

var optionFormTables = map[string]optionForms{
	"fd":           {kind: classStarter, short: "xX", valued: "dEteSocjC", long: "--exec --exec-batch"},
	"fdfind":       {kind: classStarter, short: "xX", valued: "dEteSocjC", long: "--exec --exec-batch"},
	"rg":           {kind: classStarter, long: "--pre --pre-glob --hostname-bin"},
	"tree":         {kind: classWriter, short: "oR", long: "--output"}, // -R writes 00Tree.html files
	"file":         {kind: classWriter, short: "C", valued: "mFefP", long: "--compile"},
	"inotifywait":  {kind: classWriter, short: "o", valued: "et", long: "--outfile"},
	"fsnotifywait": {kind: classWriter, short: "o", valued: "et", long: "--outfile"},
	"ab":           {kind: classWriter, short: "eg", valued: "nctsbTpuvxyzCHPAXBmZf"},
	"ss":           {kind: classWriter, short: "DK", valued: "fAFN", long: "--diag --kill"},
	"gprof":        {kind: classWriter, short: "s", valued: "AbCdeEfFIJkmnNOpPqQ", long: "--sum"},
	"journalctl":   {kind: classWriter, long: "--cursor-file --rotate --vacuum-size --vacuum-time --vacuum-files"},
	"eslint":       {kind: classWriter, short: "o", valued: "cf", long: "--fix --output-file"},
	"yq":           {kind: classWriter, short: "is", valued: "opI", long: "--inplace --in-place --split-exp --split-exp-file"}, // both programs of that name
	"setterm":      {kind: classWriter, long: "dump append", single: true},
	"openssl": {kind: classWriter, single: true, starts: true,
		long:  "out reqout respout keyout sess_out keylogfile writerand CAcreateserial CAserial certsout certout cacertsout extracertsout chainout srvcertout new x509 precert secret config engine msgfile provider-path",
		exact: "CA provider"}, // -CA counts up a serial number in a file; -CAfile and -providers only read
}

func (f optionForms) has(name string) bool {
	if hasField(f.exact, name) {
		return true
	}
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
// an option; gh, which has no options listed, only for one in the place of the
// subcommand.
func readsForms(prog string) bool {
	_, ok := optionFormTables[prog]
	return ok || hasField(lessPrograms, prog) || prog == "cargo" || prog == "kubectl" || prog == "docker" || prog == "podman"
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
		// Wildcards first: a brace can stand in a bracket class, [-{]-exec.
		case w.hasUnquotedGlob && strings.HasPrefix(w.text, "-"):
			return say("%s with a wildcard (%s) that can find a file with the name of an option that starts a program or writes a file; %s. Put quotes around it if it is meant as it stands, or write ./ in front of it for file names", progText(prog), word(w.text), unchecked)
		case w.hasUnquotedGlob && w.text != "" && strings.ContainsRune("[?", rune(w.text[0])):
			return say("%s with a wildcard (%s) that can find a file with the name of an option that starts a program or writes a file; %s. Write ./ in front of it for file names, or put quotes around it if it is meant as it stands", progText(prog), word(w.text), unchecked)
		case w.hasBrace && !expandsBraces(w.text):
			// {{.Names}}, --format={{.ID}}
		case w.hasBrace && (w.text == "" || strings.ContainsRune("-{$", rune(w.text[0]))):
			return say("%s with braces (%s) that can become an option that starts a program or writes a file; %s. Write the words out, or put quotes around them if the braces are meant as they stand", progText(prog), word(w.text), unchecked)
		}
	}
	return none
}

// writingSubcommands of programs without another table.
var writingSubcommands = map[string]string{
	"gh": "repo clone, release download, run download, gist clone",
}

// subcommandForms name the subcommands, one or two words each, that start no
// program and write no file of the host. Any other one, and any option in front of
// it that is not here, asks unless an exact rule covers the whole call.
type subcommandForms struct {
	flags, values string
	subs          string
	letters       string            // options behind the subcommand: letters, also bundled,
	long          string            // and names. Without any the options are not looked at
	own           map[string]string // more options, of one subcommand only: -H or --tree
}

// podman takes its global options behind the subcommand too, and some name a program
// (--runtime, --conmon), a file to write (--out) or another host. So this is one list
// for all subcommands of docker and podman, of options that only choose what is shown
// or done, and every other one asks.
const (
	containerLetters = "adfilnpqstv"
	containerOptions = "--help --all --filter --format --last --latest --no-trunc --quiet --size --sort --noheading --pod --digests --history --type " +
		"--follow --since --until --tail --timestamps --details --names --stream --no-stream --no-reset --interval --limit --human " +
		"--time --timeout --signal --ignore --force --volumes --link --depend --no-prune --all-tags --platform " +
		"--driver --subnet --gateway --ip-range --internal --attachable --ipv6 --label --alias --ip --verbose --no-resolve --raw"
)

const containerReads = "help, version, info, events, search, ps, images, logs, inspect, pull, stop, restart, kill, pause, unpause, wait, rm, rmi, tag, rename, top, stats, port, diff, history, " +
	"container ls, container list, container ps, container logs, container inspect, container stop, container restart, container kill, container pause, container unpause, container wait, container rm, container rename, container top, container stats, container port, container diff, container prune, " +
	"image ls, image list, image inspect, image history, image pull, image rm, image tag, image prune, " +
	"network ls, network list, network inspect, network create, network connect, network disconnect, network rm, network prune, " +
	"volume ls, volume list, volume inspect, volume create, volume rm, volume prune, " +
	"system df, system info, system events, system prune, secret ls, secret inspect"

// start is not here: with -i it hands its input to the program in the container.
// Nor is podman push, which has an option for an output file.
var subcommandTables = map[string]subcommandForms{
	// (podman's list could not be compared with a real one: the image has none.)
	// docker -c NAME is not here: a context can be another host. Neither is compose, which
	// reads files of the project first, nor the options of buildx that name a builder.
	"docker": {flags: "-D --debug -v --version --help", values: "-l --log-level",
		letters: containerLetters, long: containerOptions,
		own: map[string]string{"history": "-H", "image history": "-H", "images": "--tree", "image ls": "--tree", "image list": "--tree",
			"service inspect": "--pretty", "node inspect": "--pretty", "config inspect": "--pretty", "service logs": "--no-task-ids"},
		subs: containerReads + ", push, image push, builder prune, context ls, context list, context show, context inspect, manifest inspect, plugin ls, plugin list, plugin inspect, " +
			"service ls, service list, service ps, service logs, service inspect, stack ls, stack list, stack ps, stack services, node ls, node list, node ps, node inspect, config ls, config list, config inspect, " +
			"container remove, image remove, network remove, volume remove, secret list, checkpoint ls, checkpoint list, buildx ls, buildx du, buildx version"},
	"podman": {flags: "-v --version --help", values: "--log-level",
		letters: containerLetters, long: containerOptions,
		subs: containerReads + ", container exists, image exists, network exists, volume exists, " +
			"pod ps, pod ls, pod list, pod inspect, pod exists, pod logs, pod top, pod stats, pod stop, pod kill, pod pause, pod unpause, pod rm, pod prune, machine ls, machine list, machine info, machine inspect"},
	// The options are in optionFormTables.
	"openssl": {flags: "-help --help -version --version -v",
		subs: "help, version, list, info, errstr, ciphers, speed, prime, rand, passwd, asn1parse, x509, req, crl, crl2pkcs7, pkcs7, pkcs8, pkcs12, verify, ocsp, sess_id, s_client, s_time, storeutl, " +
			"pkey, pkeyparam, pkeyutl, rsa, rsautl, dsa, dsaparam, dhparam, ec, ecparam, genpkey, genrsa, gendsa, " +
			"dgst, mac, md5, sha1, sha224, sha256, sha384, sha512, sha3-256, sha3-512, enc, base64, aes-128-cbc, aes-256-cbc"},
}

// reads reports whether an option behind the subcommand sub is on the list. In a bundle
// a value can follow a digit or a =: -n5, -f=x.
func (t subcommandForms) reads(sub, option string) bool {
	name, _, joined := strings.Cut(option, "=")
	if t.long == "" || strings.HasPrefix(option, "--") {
		return t.long == "" || hasField(t.long, name) || hasField(t.own[sub], name)
	}
	letters := t.letters
	for _, o := range strings.Fields(t.own[sub]) {
		if len(o) == 2 {
			letters += o[1:]
		}
	}
	for i, c := range name[1:] {
		if i > 0 && c >= '0' && c <= '9' {
			return true
		}
		if !strings.ContainsRune(letters, c) {
			return false
		}
	}
	return !joined || len(name) > 1
}

// unlisted returns the words in the place of the subcommand when they are not on the
// list, or the first option that is not. No words behind the program are ok here.
func (t subcommandForms) unlisted(args []parsedWord) (what string, option, ok bool) {
	for len(args) > 0 && isFixedWord(args[0]) && strings.HasPrefix(args[0].text, "-") {
		name, _, joined := strings.Cut(args[0].text, "=")
		switch {
		case hasField(t.values, name) && joined:
			args = args[1:]
		case hasField(t.values, name) && len(args) > 1 && isFixedWord(args[1]):
			args = args[2:]
		case hasField(t.flags, args[0].text):
			args = args[1:]
		default:
			return args[0].text, true, false
		}
	}
	if len(args) == 0 {
		return "", false, true
	}
	first := args[0].text
	if !isFixedWord(args[0]) {
		return first, false, false
	}
	listed, group, name := false, false, first
	for _, sub := range strings.Split(t.subs, ", ") {
		listed = listed || sub == first
		if second, ok := strings.CutPrefix(sub, first+" "); ok && first != "" {
			group = true // alone it prints its help
			if len(args) > 1 && isFixedWord(args[1]) && args[1].text == second {
				listed, name = true, sub
			}
			listed = listed || len(args) == 1
		}
	}
	switch {
	case !listed && group:
		return first + " " + args[1].text, false, false
	case !listed:
		return first, false, false
	}
	for _, w := range args[1:] {
		if len(w.text) > 1 && w.text[0] == '-' && !t.reads(name, w.text) {
			return w.text, true, false
		}
	}
	return "", false, true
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
	"gh": "extension, extensions, ext, alias, config set",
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
	if t, ok := subcommandTables[prog]; ok && prog != "openssl" {
		if sub, option, ok := t.unlisted(words[1:]); option {
			return say("%s with %s, which is not on the gate's list of options that start no program, write no files and choose no other host", progText(prog), word(sub))
		} else if !ok {
			return say("%s with %s, which is not on the gate's list of subcommands that start no program and write no files", progText(prog), word(sub))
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
	if hasField(lessPrograms, prog) {
		return checkLess(prog, words[1:])
	}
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
	if prog == "xxd" {
		return checkXXD(words[1:])
	}
	if prog == "openssl" {
		if len(words) == 1 {
			return say("openssl without a subcommand, which can take commands that write files from its input")
		}
		if sub, option, ok := subcommandTables[prog].unlisted(words[1:]); option {
			return say("openssl with %s in front of its subcommand, which is not an option on the gate's list, so it can write files", word(sub))
		} else if !ok {
			return say("openssl with %s, which is not on the gate's list of subcommands that only read, so it can write files", word(sub))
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
