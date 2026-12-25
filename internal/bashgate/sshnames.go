package bashgate

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// ---------------------------------------------------------------------------
// Files in GIT_SSH_COMMAND that cannot be told
//
// ssh -i ~/.ssh/id_%h, ssh -F "$CONF" and ssh -F conf* name a file that depends on the
// remote, on another variable or on what is in a folder. namesInSSH cannot return such a
// name, so while the owner's Env has one, every write asks (the user's decision, backlog
// #211). ssh -p $PORT is no better: with PORT='22 -oProxyCommand=./x' it has one option more,
// so a variable without quotes counts too. And a command that sets a variable which the
// value reads asks, quoted or not. The settings page shows the text of SSHWriteNote.
// ---------------------------------------------------------------------------

const sshVariable = "GIT_SSH_COMMAND"

// sshDepth is how many commands in quotes in one another are read, sh -c 'sh -c "…"'. A
// quote with a backslash takes twice as many of them in each, so nobody writes more.
const sshDepth = 8

const setsReadVariable = "sets %s, which " + sshVariable + " in the Env of the Pod or the bot reads, so ssh could be given other options or another file"

var anyFileReason = say(sshVariable + " in the Env of the Pod or the bot names a file through a wildcard, a variable, a token or a .. below /proc or /dev, can be given more options by a variable without quotes, or runs a command in $(...), so any file could be the one that ssh reads; its owner can change that there")

// sshCommand is what the gate knows of an owner's GIT_SSH_COMMAND.
type sshCommand struct {
	untold   string   // a word that names a file which cannot be told or that can become more options, or ""
	readsAny bool     // it can read any variable
	reads    []string // but not HOME and PWD: a command that sets these asks in every Pod
	readsOld bool     // it can read OLDPWD, which every cd sets
	runs     bool     // it runs a command in $(...) or backquotes, which can read any variable
	inText   bool     // untold is a command in quotes with a variable in its text
	// It sets HOME or PWD itself, so $HOME/a is no known file.
	setsHome, setsPWD bool
}

func readSSHCommand(value string) *sshCommand {
	c := &sshCommand{}
	c.collect(value, sshDepth)
	slices.Sort(c.reads)
	c.reads = slices.DeleteFunc(slices.Compact(c.reads), func(name string) bool { return name == "HOME" || name == "PWD" })
	c.readsOld = c.readsOld || slices.Contains(c.reads, "OLDPWD")
	if c.untold = c.untoldIn(value, sshDepth); c.runs {
		c.readsAny, c.untold = true, "$(…)"
	}
	return c
}

var (
	sshRead = regexp.MustCompile(`\$\{?#?([A-Za-z_][A-Za-z0-9_]*)`)
	// ${!X}, and $'\x24X' for the next shell
	sshReadsAny = regexp.MustCompile(`\$\{!|\$'[^']*\\`)
	sshRuns     = regexp.MustCompile("`|[$<>]\\(")
	// These read a name without a $, in the shell and in perl, awk, python3, node and others.
	sshBareRead = regexp.MustCompile(`\(\(|\$\[|\$\{[^}]*(?:\[|:[^-=?+])|\[\[|\b(?:let|eval|printenv|declare|typeset|ENV|ENVIRON|environ|getenv|process\.env)\b`)
	// These can list all variables.
	sshLists   = regexp.MustCompile(`\b(?:env|printenv|set|export|declare|typeset|compgen|OLDPWD)\b`)
	sshSets    = regexp.MustCompile(`(?:^|[^$A-Za-z0-9_{])(HOME|PWD)(?:[^A-Za-z0-9_]|$)`)
	identifier = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)
)

// collect finds the names of the variables, in every shell that reads a part of s.
func (c *sshCommand) collect(s string, depth int) {
	for _, m := range sshRead.FindAllStringSubmatch(s, -1) {
		c.reads = append(c.reads, m[1])
	}
	if sshReadsAny.MatchString(s) {
		c.readsAny, c.readsOld = true, true
	}
	if sshRuns.MatchString(s) {
		c.runs, c.readsOld = true, c.readsOld || sshLists.MatchString(s)
	}
	if sshBareRead.MatchString(s) {
		c.reads = append(c.reads, identifier.FindAllString(s, -1)...)
	}
	for _, m := range sshSets.FindAllStringSubmatch(s, -1) {
		c.setsHome, c.setsPWD = c.setsHome || m[1] == "HOME", c.setsPWD || m[1] == "PWD"
	}
	for _, w := range shellWords(s) {
		if w != s && strings.ContainsAny(w, "$` \t\n") {
			if depth <= 1 {
				c.readsAny, c.readsOld = true, true
				return
			}
			c.collect(w, depth-1)
		}
	}
}

// addSSHCommand is for the value of the Pod and for the one of the bot.
func (g *gatePaths) addSSHCommand(value string) {
	if value == "" {
		return
	}
	c := readSSHCommand(value)
	g.anyFile = g.anyFile || c.untold != ""
	g.sshReadsAny = g.sshReadsAny || c.readsAny
	g.sshReadsOld = g.sshReadsOld || c.readsOld
	g.sshReads = append(g.sshReads, c.reads...)
}

// steersSSH reports whether an owner's GIT_SSH_COMMAND reads the variable, so that a
// command which sets it chooses the options of ssh: PORT='22 -oProxyCommand=./x' git fetch.
func (g *gatePaths) steersSSH(name string) bool {
	return g.sshReadsAny || slices.Contains(g.sshReads, name)
}

func (p *astExtractor) checkSteersSSH(name string) {
	if p.paths().steersSSH(name) {
		p.failOpaque(say(setsReadVariable, word(name)))
	}
}

var (
	variableName = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)(?::[A-Za-z]+)?[ \t]*[:?+!]*$`)
	optionStart  = regexp.MustCompile(`^--?[A-Za-z]`)
)

// variablesInWord finds every NAME of NAME=VALUE at the start of a word, behind a = or a
// comma (--env=A=1,NAME=1) and behind an option's letters (-DNAME=1, -xeNAME=1, where the
// letters could be part of the name). cmake writes NAME:TYPE=VALUE. A program can also take
// spaces or a + in front, or the dash itself.
func variablesInWord(w string) (names []string) {
	add := func(s string) {
		if m := variableName.FindStringSubmatch(strings.TrimLeft(s, " \t\n+")); m != nil {
			names = append(names, m[1])
		}
	}
	for first := true; ; first = false {
		at := strings.IndexAny(w, "=,")
		if at < 0 {
			return names
		}
		switch piece := w[:at]; {
		case w[at] == ',':
		case first && strings.HasPrefix(piece, "--"):
			add(piece[2:])
		case first && optionStart.MatchString(piece):
			for i := 1; i < len(piece); i++ {
				add(piece[i:])
			}
		default:
			add(piece)
		}
		w = w[at+1:]
	}
}

// commitMessage is an option of git commit whose value is the next word, also behind -a
// and -q in one word.
var commitMessage = regexp.MustCompile(`^(?:-[aq]*m|--message)$`)

// onlyMentions finds the words of a git command that are searched for or are a message, so
// that a NAME= in them sets nothing: git grep, the value of -S and -G of git log, and the
// one of -m of git commit. Every other word on the line counts.
func onlyMentions(prog string, words []parsedWord) map[int]bool {
	only := map[int]bool{}
	at := findCLISubcommandIndex(prog, words)
	if prog != "git" || !isImageProgram(words[0].text) || at < 0 || at >= len(words) || !isFixedWord(words[at]) {
		return only
	}
	for i := at + 1; i < len(words); i++ {
		w := words[i].text
		value := false                             // the next word is one
		if w == "--" && words[at].text != "grep" { // only paths come after it
			break
		}
		switch words[at].text {
		case "grep":
			only[i] = true
		case "log":
			only[i] = strings.HasPrefix(w, "-S") || strings.HasPrefix(w, "-G")
			value = w == "-S" || w == "-G"
		case "commit":
			flags, _, message := strings.Cut(w, "m")
			only[i] = strings.HasPrefix(w, "--message=") || message && strings.HasPrefix(flags, "-") && strings.Trim(flags[1:], "aq") == ""
			value = commitMessage.MatchString(w)
		}
		if value && i+1 < len(words) {
			i++
			only[i] = true
		}
	}
	return only
}

// isImageProgram: a name alone, or a path in a folder where the image has its programs.
// ./rg can be a script of the workspace that does something else.
func isImageProgram(name string) bool {
	return !strings.Contains(name, "/") || slices.Contains(model.PodPathDirs, path.Dir(name))
}

// checkVariablesInWords: make, just, systemd-run -E and others hand NAME=VALUE among their
// words on to what they run. What only prints or finds its words does not. A name that the
// value has counts for every program. While any variable counts, the others do only for
// make and just, which are known for it: go test -run=X sets none.
func (p *astExtractor) checkVariablesInWords(words []parsedWord) {
	prog := programName(words)
	g := p.paths()
	if !g.sshReadsAny && len(g.sshReads) == 0 || hasField("echo printf grep rg", prog) && isImageProgram(words[0].text) {
		return
	}
	mentions := onlyMentions(prog, words)
	makes := hasField("make gmake just", prog)
	for i, w := range words[1:] {
		if mentions[i+1] {
			continue
		}
		for _, name := range variablesInWord(w.text) {
			if makes || slices.Contains(g.sshReads, name) {
				p.checkSteersSSH(name)
			}
		}
		if makes && !isFixedWord(w) && !cannotBeOption(w) {
			p.failOpaque(say("runs %s with a word that is not fixed (%s) and could set a variable that "+sshVariable+" in the Env of the Pod or the bot reads", progText(prog), word(w.text)))
		} else if set, _, _ := strings.Cut(words[i].text, "="); prog == "just" && len(set) > 2 && strings.HasPrefix("--set", set) { // just --set PORT 1, --s PORT 1
			p.checkSteersSSH(w.text)
		} else if set, name, _ := strings.Cut(w.text, "="); prog == "just" && len(set) > 2 && strings.HasPrefix("--set", set) { // --set=PORT 1
			p.checkSteersSSH(name)
		}
	}
}

// SSHWriteNote says for the settings page of a Pod or a bot with this Env what asks in
// rules mode because of its GIT_SSH_COMMAND, or "" when nothing does. It is made of what
// the gate goes by (addSSHCommand).
func SSHWriteNote(env map[string]string) string {
	value := env[sshVariable]
	if value == "" {
		return ""
	}
	c := readSSHCommand(value)
	var note []string
	add := func(format string, a ...any) { note = append(note, fmt.Sprintf(format, a...)) }
	if c.untold != "" {
		why := fmt.Sprintf("names a file through a wildcard, a variable or a %% token, or can be given more options by a variable without quotes (%s)", shorten(c.untold, 60))
		advice := "write the path out and put double quotes around other variables; $HOME, $PWD and ~ can stay"
		switch {
		case nameLeavesLink(c.untold):
			why, advice = fmt.Sprintf("names a file with a .. below /proc or /dev, which can lead anywhere (%s)", shorten(c.untold, 60)), "write out the path that it leads to"
		case c.runs:
			why, advice = "runs a command in $(…) or backquotes, and the gate cannot tell what that gives to ssh", "write what it gives into the value"
		case c.inText:
			advice = "write the name or number itself: double quotes do not help inside of a command that is in quotes already"
		}
		add("In Rules mode, every command that the gate sees writing a file asks, and so does every write_file and edit_file (also in All commands mode), whatever the allow rules are, because %s %s. To stop the asking, %s.", sshVariable, why, advice)
	}
	sets := ""
	if c.readsAny {
		sets = "any variable"
	} else if len(c.reads) > 0 {
		sets = shorten(strings.Join(c.reads, " or "), 100)
	}
	if sets != "" {
		if c.readsOld {
			sets += ", as every cd does,"
		}
		add("In Rules mode, a command that sets %s asks, whatever the allow rules are, because %s can read it.", sets, sshVariable)
		if !c.runs { // the advice is there already
			add("To stop that, write the number or name itself in the place of the variable.")
		}
	}
	if c.untold != "" {
		add("What git checkout, make and scripts write is not checked.")
	}
	return strings.Join(note, " ")
}

func shorten(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

var (
	sshKnownStart = regexp.MustCompile(`^(?:~|\$PWD|\$\{PWD\})(/|$)`)
	sshHome       = regexp.MustCompile(`\$HOME([^A-Za-z0-9_]|$)|\$\{HOME\}`)
	sshToken      = regexp.MustCompile(`%[A-Za-z]`)
	sshBraces     = regexp.MustCompile(`\{[^{}]*(?:,|\.\.)`) // bash -c 'ssh -F {a,b}'
	sshSettingKey = regexp.MustCompile(`(?s)^[\s"']*([A-Za-z0-9]+)["']?(?:\s*=\s*|\s+)(.*)$`)
	sshAssignment = regexp.MustCompile(`(?s)^[A-Za-z_][A-Za-z0-9_]*\+?=(.*)$`)
	// The host and the port, as words of nc %h %p and ssh -W [%h]:%p.
	sshHostWord = regexp.MustCompile(`^(?:[][:@,]*%[hnpr])+[][:@,]*$`)
)

// untoldName reports whether name is a path of which a part is only known when ssh runs,
// or that leaves a link of the kernel with a .. (leavesLink).
func (c *sshCommand) untoldName(name string) bool {
	if nameLeavesLink(name) {
		return true
	}
	if !(c.setsHome && strings.HasPrefix(name, "~") || c.setsPWD && strings.HasPrefix(name, "$")) {
		name = sshKnownStart.ReplaceAllString(name, "$1")
	}
	if !c.setsHome {
		name = sshHome.ReplaceAllString(name, "$1")
	}
	return strings.HasPrefix(name, "~") || strings.ContainsAny(name, "*?[$`") || sshBraces.MatchString(name) ||
		sshToken.MatchString(strings.ReplaceAll(name, "%%", ""))
}

// untoldIn returns the first word of a command in the shell's language that names a file
// in such a way, or that can become several words, or "". What names no file (-W %h:%p),
// also when it is a variable in double quotes (-l "$USER"), does not count.
func (c *sshCommand) untoldIn(command string, depth int) string {
	for _, words := range shellCommands(command, true) {
		for _, w := range words {
			if c.changes(w.split) {
				return w.text
			}
		}
		if w := c.untoldInWords(words, depth); w != "" {
			return w
		}
	}
	return ""
}

// changes: one of the variables is not $HOME or $PWD, or is not what it was.
func (c *sshCommand) changes(names []string) bool {
	return slices.ContainsFunc(names, func(name string) bool {
		return !(name == "HOME" && !c.setsHome || name == "PWD" && !c.setsPWD)
	})
}

func (c *sshCommand) untoldInWords(words []shellWord, depth int) string {
	for len(words) > 0 { // A=1 exec env B=2 ssh
		if m := sshAssignment.FindStringSubmatch(words[0].text); m != nil {
			if c.untoldName(m[1]) { // SSH_ASKPASS=$X, LD_PRELOAD=$X
				return words[0].text
			}
		} else if !hasField("exec command env nohup", words[0].text) {
			break
		}
		words = words[1:]
	}
	if len(words) == 0 {
		return ""
	}
	prog := words[0].text
	if c.untoldName(prog) && prog != "[" && prog != "[[" {
		return prog
	}
	prog = strings.TrimPrefix(strings.TrimPrefix(prog, "/usr"), "/bin/")
	if prog == "ssh" {
		return c.untoldInSSH(words[1:], depth)
	}
	relay := hasField("nc ncat netcat connect connect-proxy corkscrew cloudflared", prog)
	for _, w := range words[1:] {
		switch {
		case isAllArguments(w.text), relay && sshHostWord.MatchString(w.text):
		case strings.ContainsFunc(w.text, unicode.IsSpace):
			if name := c.untoldInside(w, w.text, depth); name != "" {
				return name
			}
		case c.untoldName(w.text):
			return w.text
		}
	}
	return ""
}

// isAllArguments is for the words that git puts behind the command: the host, and what
// to run there.
func isAllArguments(w string) bool { return w == "$@" || w == "$*" || w == "${@}" || w == "${*}" }

// untoldInside reads s, one word or the end of one, as a command. Too many in one another
// are not told, and neither is one with the text of a variable in it, quoted or not.
func (c *sshCommand) untoldInside(w shellWord, s string, depth int) string {
	if depth <= 1 || c.changes(w.quoted) {
		c.inText = c.changes(w.quoted)
		return w.text
	}
	return c.untoldIn(s, depth-1)
}

func (c *sshCommand) untoldInSSH(args []shellWord, depth int) string {
	for i := 0; i < len(args); i++ {
		word := args[i]
		w := word.text
		if !strings.HasPrefix(w, "-") || w == "-" {
			if c.untoldName(w) && !isAllArguments(w) && !sshHostWord.MatchString(w) {
				return w // $OPTIONS
			}
			continue
		}
		at := strings.IndexAny(w, sshValues)
		if at < 0 {
			if c.untoldName(w) {
				return w
			}
			continue
		}
		if c.untoldName(w[:at]) {
			return w
		}
		option, val := w[at], w[at+1:]
		if val == "" && i+1 < len(args) {
			i++
			word = args[i]
			val = word.text
		} else if val == "" && (option == 'o' || strings.IndexByte(sshFiles, option) >= 0) {
			return w // takes the host that git puts behind it
		}
		name := ""
		switch {
		case option == 'o':
			name = c.untoldInSetting(word, val, depth)
		case strings.IndexByte(sshFiles, option) >= 0, strings.Contains(val, "/"): // -L "$DIR/sock:host:22"
			if c.untoldName(val) {
				name = val
			}
		}
		if name != "" {
			return name
		}
	}
	return ""
}

// untoldInSetting is for the value of -o.
func (c *sshCommand) untoldInSetting(w shellWord, setting string, depth int) string {
	m := sshSettingKey.FindStringSubmatch(setting)
	if m == nil {
		if c.untoldName(setting) {
			return setting // $NAME=a
		}
		return ""
	}
	switch key := strings.ToLower(m[1]); {
	case strings.Contains(key, "command"):
		return c.untoldInside(w, m[2], depth)
	case strings.Contains(key, "file"), hasField(sshFileKeys, key), strings.Contains(m[2], "/"):
		for _, w := range shellWords(m[2]) { // UserKnownHostsFile takes several
			if c.untoldName(w) {
				return setting
			}
		}
	}
	return ""
}
