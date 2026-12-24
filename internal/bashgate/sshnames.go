package bashgate

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// ---------------------------------------------------------------------------
// Files in GIT_SSH_COMMAND that cannot be told
//
// ssh -i ~/.ssh/id_%h, ssh -F "$CONF" and ssh -F conf* name a file that depends on the
// remote, on another variable or on what is in a folder. namesInSSH cannot return such a
// name, so while the owner's Env has one, every write asks (the user's decision, backlog
// #211). The settings page shows the text of SSHWriteNote.
// ---------------------------------------------------------------------------

const sshVariable = "GIT_SSH_COMMAND"

// sshDepth is how many commands in quotes in one another are read, sh -c 'sh -c "…"'. A
// quote with a backslash takes twice as many of them in each, so nobody writes more.
const sshDepth = 16

var anyFileReason = say(sshVariable + " in the Env of the Pod or the bot names a file through a wildcard, a variable or a token, so any file could be the one that ssh reads; its owner can write the path out there")

// SSHWriteNote says why every write of a file asks in rules mode, for the settings page of
// a Pod or a bot with this Env, or "". The gate asks exactly while there is a note.
func SSHWriteNote(env map[string]string) string {
	name := untoldSSHName(env[sshVariable], sshDepth)
	if name == "" {
		return ""
	}
	if r := []rune(name); len(r) > 60 {
		name = string(r[:60]) + "…"
	}
	return fmt.Sprintf("In Rules mode, every command of the bot that writes a file asks, because %s names a file through a wildcard, a variable or a %% token (%s), so any file could be the one that ssh reads. Write the path out there to change that; $HOME, $PWD and ~ can stay.", sshVariable, name)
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

// untold reports whether name is a path of which a part is only known when ssh runs.
func untold(name string) bool {
	name = sshKnownStart.ReplaceAllString(name, "$1")
	name = sshHome.ReplaceAllString(name, "$1")
	return strings.HasPrefix(name, "~") || strings.ContainsAny(name, "*?[$`") || sshBraces.MatchString(name) ||
		sshToken.MatchString(strings.ReplaceAll(name, "%%", ""))
}

// untoldSSHName returns the first word of a command in the shell's language that names a
// file in such a way, or "". What names no file (-l "$USER", -W %h:%p) does not count.
func untoldSSHName(command string, depth int) string {
	for _, words := range shellCommands(command, true) {
		if name := untoldInWords(words, depth); name != "" {
			return name
		}
	}
	return ""
}

func untoldInWords(words []string, depth int) string {
	for len(words) > 0 { // A=1 exec env B=2 ssh
		if m := sshAssignment.FindStringSubmatch(words[0]); m != nil {
			if strings.Contains(m[1], "/") && untold(m[1]) {
				return words[0]
			}
		} else if !hasField("exec command env nohup", words[0]) {
			break
		}
		words = words[1:]
	}
	if len(words) == 0 {
		return ""
	}
	prog := words[0]
	if untold(prog) && prog != "[" && prog != "[[" {
		return prog
	}
	prog = strings.TrimPrefix(strings.TrimPrefix(prog, "/usr"), "/bin/")
	if prog == "ssh" {
		return untoldInSSH(words[1:], depth)
	}
	relay := hasField("nc ncat netcat connect connect-proxy corkscrew cloudflared", prog)
	for _, w := range words[1:] {
		switch {
		case isAllArguments(w), relay && sshHostWord.MatchString(w):
		case strings.ContainsFunc(w, unicode.IsSpace):
			if name := untoldInside(w, depth); name != "" {
				return name
			}
		case untold(w):
			return w
		}
	}
	return ""
}

// isAllArguments is for the words that git puts behind the command: the host, and what
// to run there.
func isAllArguments(w string) bool { return w == "$@" || w == "$*" || w == "${@}" || w == "${*}" }

// untoldInside reads one word as a command. Too many in one another are not told.
func untoldInside(w string, depth int) string {
	if depth <= 1 {
		return w
	}
	return untoldSSHName(w, depth-1)
}

func untoldInSSH(args []string, depth int) string {
	for i := 0; i < len(args); i++ {
		w := args[i]
		if !strings.HasPrefix(w, "-") || w == "-" {
			if untold(w) && !isAllArguments(w) && !sshHostWord.MatchString(w) {
				return w // $OPTIONS
			}
			continue
		}
		at := strings.IndexAny(w, sshValues)
		if at < 0 {
			if untold(w) {
				return w
			}
			continue
		}
		if untold(w[:at]) {
			return w
		}
		option, val := w[at], w[at+1:]
		if val == "" && i+1 < len(args) {
			i++
			val = args[i]
		} else if val == "" && (option == 'o' || strings.IndexByte(sshFiles, option) >= 0) {
			return w // takes the host that git puts behind it
		}
		name := ""
		switch {
		case option == 'o':
			name = untoldInSetting(val, depth)
		case strings.IndexByte(sshFiles, option) >= 0, strings.Contains(val, "/"): // -L "$DIR/sock:host:22"
			if untold(val) {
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
func untoldInSetting(setting string, depth int) string {
	m := sshSettingKey.FindStringSubmatch(setting)
	if m == nil {
		if untold(setting) {
			return setting // $NAME=a
		}
		return ""
	}
	switch key := strings.ToLower(m[1]); {
	case strings.Contains(key, "command"):
		return untoldInside(m[2], depth)
	case strings.Contains(key, "file"), hasField(sshFileKeys, key), strings.Contains(m[2], "/"):
		for _, w := range shellWords(m[2]) { // UserKnownHostsFile takes several
			if untold(w) {
				return setting
			}
		}
	}
	return ""
}
