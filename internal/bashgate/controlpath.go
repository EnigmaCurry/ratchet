package bashgate

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"
)

// ---------------------------------------------------------------------------
// Files that decide what a checked program runs
//
// git, ssh, curl and the others read settings from files, and several settings
// name a program to run. A script that writes such a file and then starts the
// program gets past every option table, so writing one asks. Only direct,
// literal ways of writing are found: redirections and the destinations of the
// common copying tools. See "known residuals" in docs/design.md for the rest.
// ---------------------------------------------------------------------------

const podHome = "/workspace/home"

// controlNames are files and folders that count wherever they are.
var controlNames = map[string]bool{
	".git": true, ".gitmodules": true, ".gitattributes": true, ".gitconfig": true,
	".ssh": true, ".curlrc": true, "_curlrc": true, ".wgetrc": true, ".netrc": true, "_netrc": true,
	".kube": true, ".terraformrc": true, ".terraform.d": true,
	".popt":    true, // rsync: option aliases, which can name programs
	".lesskey": true, ".lessfilter": true,
}

// controlConfigPrefixes are names below a .config folder, by their start.
var controlConfigPrefixes = []string{"git", "gh", "curl", "wget", "rsync", "doctl", "kube", "lesskey", "popt"}

// controlEtcPrefixes are system-wide settings of the same programs.
var controlEtcPrefixes = []string{"/etc/gitconfig", "/etc/gitattributes", "/etc/ssh", "/etc/wgetrc", "/etc/curlrc", "/etc/popt", "/etc/rsync", "/etc/kubernetes"}

var gitHookNames = map[string]bool{
	"applypatch-msg": true, "pre-applypatch": true, "post-applypatch": true, "pre-commit": true, "pre-merge-commit": true,
	"prepare-commit-msg": true, "commit-msg": true, "post-commit": true, "pre-rebase": true, "post-checkout": true, "post-merge": true,
	"pre-push": true, "pre-receive": true, "update": true, "proc-receive": true, "post-receive": true, "post-update": true,
	"reference-transaction": true, "push-to-checkout": true, "pre-auto-gc": true, "post-rewrite": true, "sendemail-validate": true,
	"fsmonitor-watchman": true, "post-index-change": true,
}

// isToolControlPath checks a path as far as it is known. Unknown parts are
// ordinary names in it.
func isToolControlPath(p string) bool {
	p = path.Clean(p)
	comps := strings.Split(p, "/")
	for i, c := range comps {
		last := i == len(comps)-1
		switch {
		case controlNames[c], strings.HasSuffix(c, ".git") && !last:
			return true
		case c == ".config":
			if last {
				return true
			}
			for _, pre := range controlConfigPrefixes {
				if strings.HasPrefix(comps[i+1], pre) {
					return true
				}
			}
		case c == "hooks" && !last && gitHookNames[comps[i+1]]:
			return true
		case strings.HasPrefix(c, ".") && strings.ContainsAny(c, "*?["):
			for name := range controlNames {
				if MatchGlob(c, name) {
					return true
				}
			}
			if MatchGlob(c, ".config") {
				return true
			}
		}
		if c == ".local" && i+1 < len(comps) && comps[i+1] == "bin" {
			return true // on PATH
		}
	}
	for _, pre := range controlEtcPrefixes {
		if strings.HasPrefix(p, pre) {
			return true
		}
	}
	return false
}

// workDirs is every folder the script could be in. A `cd` can fail or be in a
// branch or subshell, so it only ever adds folders.
type workDirs struct {
	known   []string // absolute
	unknown bool     // may also be somewhere that cannot be told
}

const maxWorkDirs = 64

func (d *workDirs) add(p string) {
	for _, k := range d.known {
		if k == p {
			return
		}
	}
	if len(d.known) >= maxWorkDirs {
		d.unknown = true
		return
	}
	d.known = append(d.known, p)
}

func startDir(cwd string) string {
	cwd = strings.TrimSpace(cwd)
	switch {
	case cwd == "":
		return "/workspace"
	case cwd == "~":
		return podHome
	case strings.HasPrefix(cwd, "~/"):
		return path.Clean(podHome + cwd[1:])
	}
	return path.Join("/workspace", "/"+strings.TrimPrefix(cwd, "/workspace"))
}

// fixedPath returns the path of a word whose only unknown part is a leading
// $HOME or $PWD. base is "" for $PWD and for relative paths.
func fixedPath(w parsedWord) (p string, relative, ok bool) {
	text := w.text
	if w.tilde {
		return podHome + strings.TrimPrefix(text, "~"), false, true
	}
	if !w.dynamic && !w.hasUnquotedGlob {
		return text, !strings.HasPrefix(text, "/"), true
	}
	stars := 0
	for _, a := range w.parts {
		if a.Kind == TmplStar {
			stars++
		}
	}
	if stars != 1 || w.parts[0].Kind != TmplStar || w.hasUnquotedGlob || w.hasBrace {
		return "", false, false
	}
	if rest := strings.TrimPrefix(text, "$HOME"); rest != text && (rest == "" || rest[0] == '/') {
		return podHome + rest, false, true
	}
	if rest := strings.TrimPrefix(text, "$PWD"); rest != text && (rest == "" || rest[0] == '/') {
		return "." + rest, true, true
	}
	return "", false, false
}

// noteCd records a change of folder.
func (p *astExtractor) noteCd(words []parsedWord) {
	if len(words) == 1 {
		p.dirs.add(podHome)
		return
	}
	if len(words) == 2 && !words[1].dynamic && words[1].text == "-" {
		return // back to a folder that is in the list already
	}
	target, relative, ok := "", false, false
	if len(words) == 2 {
		target, relative, ok = fixedPath(words[1])
	}
	if !ok || strings.HasPrefix(target, "-") {
		for _, w := range words[1:] {
			if isToolControlPath(w.text) {
				p.dirs.add(path.Clean("/unknown/" + w.text))
			}
		}
		p.dirs.unknown = true
		return
	}
	if !relative {
		p.dirs.add(path.Clean(target))
		return
	}
	for _, d := range append([]string(nil), p.dirs.known...) {
		p.dirs.add(path.Join(d, target))
	}
	if p.dirs.unknown && isToolControlPath(target) {
		p.dirs.add(path.Clean("/unknown/" + target))
	}
	if p.loopDepth > 0 {
		p.dirs.unknown = true // every pass starts where the last one ended
	}
}

// noteWrite records that the script writes to (or removes) w. Writing to a
// control path asks at once; writing to an unknown place asks when a checked
// program runs after it.
func (p *astExtractor) noteWrite(w parsedWord) {
	if p.opaque {
		return
	}
	target, relative, ok := fixedPath(w)
	if !ok {
		if isToolControlPath(w.text) || isSensitiveControlPath(w.text) || w.hasBrace && mentionsControlName(w.text) {
			p.failOpaque(controlWriteReason(w))
			return
		}
		p.noteUnknownWrite()
		return
	}
	if !relative {
		if isToolControlPath(target) || isSensitiveControlPath(target) {
			p.failOpaque(controlWriteReason(w))
		}
		return
	}
	for _, d := range append([]string{"."}, p.dirs.known...) {
		if full := path.Join(d, target); isToolControlPath(full) || isSensitiveControlPath(full) {
			p.failOpaque(controlWriteReason(w))
			return
		}
	}
	if p.dirs.unknown {
		p.noteUnknownWrite()
	}
	if p.loopDepth > 0 {
		p.loopRelWrite = true
	}
}

func mentionsControlName(s string) bool {
	for name := range controlNames {
		if strings.Contains(s, name) {
			return true
		}
	}
	return strings.Contains(s, ".config") || strings.Contains(s, "{") && strings.Contains(s, ".")
}

func controlWriteReason(w parsedWord) string {
	return fmt.Sprintf("writes to %s, which can decide what programs like git, ssh or the shell run", echoWord(w, "a settings file"))
}

const unknownWriteReason = "writes to a place that is only known when it runs, next to %s, which reads settings from files; write the path out"

func (p *astExtractor) noteUnknownWrite() {
	p.unknownWrite = true
	if p.loopDepth > 0 && p.loopChecked != "" {
		p.failOpaque(fmt.Sprintf(unknownWriteReason, p.loopChecked))
	}
}

// noteCheckedProgram is called for each program with an option table, before
// its own writes are recorded.
func (p *astExtractor) noteCheckedProgram(prog string) {
	if p.unknownWrite {
		p.failOpaque(fmt.Sprintf(unknownWriteReason, prog))
		return
	}
	if p.loopDepth > 0 {
		p.loopChecked = prog
	}
}

func readsSettings(prog string) bool {
	if _, ok := transportOptionAllowLists[prog]; ok {
		return true
	}
	_, ok := cliGlobalFlagTables[prog]
	return ok
}

// writeDest says which arguments of a writing tool are destinations.
type writeDest uint8

const (
	destAll  writeDest = iota // every operand
	destLast                  // the last operand, or all with an option like -t DIR
)

// writingTools lists the common tools that write, change or remove the files
// they are given. curl, wget, tar and dd are read by option in noteToolWrites.
var writingTools = map[string]writeDest{
	"tee": destAll, "touch": destAll, "mkdir": destAll, "truncate": destAll, "chmod": destAll, "chown": destAll, "chgrp": destAll,
	"rm": destAll, "rmdir": destAll, "unlink": destAll, "shred": destAll, "patch": destAll,
	"mv": destAll, "ln": destAll, // the source is changed or becomes reachable by another name
	"cp": destLast, "install": destLast, "rsync": destLast, "scp": destLast,
}

// noteToolWrites records what a command writes through its arguments.
func (p *astExtractor) noteToolWrites(prog string, words []parsedWord) {
	args := words[1:]
	if kind, ok := writingTools[prog]; ok {
		var operands []parsedWord
		all, plain := kind == destAll, false
		if spec, ok := transportOptionAllowLists[prog]; ok {
			_, _, operands = optionValues(args, spec)
			args = nil
		}
		for _, w := range args {
			switch {
			case plain || !startsWithDash(w):
				operands = append(operands, w)
			case !w.dynamic && w.text == "--":
				plain = true
			default:
				if prog == "cp" || prog == "install" || prog == "mv" || prog == "ln" {
					// -t DIR, --target-directory=DIR, install -d DIR...
					long := strings.HasPrefix(w.text, "--")
					if long && (strings.HasPrefix(w.text, "--t") || strings.HasPrefix(w.text, "--d")) || !long && strings.ContainsAny(w.text, "tdD") {
						all = true
						if i := strings.IndexByte(w.text, '='); i >= 0 {
							p.noteWrite(wordTail(w, i+1))
						} else if i := strings.IndexByte(w.text, 't'); !long && i >= 0 && i+1 < len(w.text) {
							p.noteWrite(wordTail(w, i+1))
						}
					}
				}
			}
		}
		if all {
			for _, w := range operands {
				p.noteWrite(w)
			}
		}
		if len(operands) == 0 {
			return
		}
		dest := operands[len(operands)-1]
		if kind == destLast && len(operands) < 2 && !all {
			return
		}
		if (prog == "rsync" || prog == "scp") && !dest.dynamic {
			if host, _, remote := strings.Cut(dest.text, ":"); remote && !strings.Contains(host, "/") {
				return
			}
		}
		for _, src := range operands[:len(operands)-1] {
			if src.unquoted || src.hasMultiWordParam {
				p.noteUnknownWrite() // may be several words or none, so the last word may not be the destination
				break
			}
		}
		p.noteWrite(dest)
		for _, src := range operands[:len(operands)-1] {
			// `cp -r x/.git r` puts a .git into r.
			if base := path.Base(path.Clean(src.text)); controlNames[base] && !p.opaque {
				p.failOpaque(controlWriteReason(src))
			}
		}
		return
	}
	switch prog {
	case "dd":
		for _, w := range args {
			if strings.HasPrefix(w.text, "of=") {
				p.noteWrite(wordTail(w, 3))
			} else if w.unquoted || w.hasMultiWordParam || w.dynamic && len(w.parts) > 0 && w.parts[0].Kind == TmplStar {
				p.noteUnknownWrite()
			}
		}
	case "curl", "wget", "tar":
		spec := transportOptionAllowLists[prog]
		values, letters, _ := optionValues(args, spec)
		inCwd := staticWord("./downloaded")
		switch prog {
		case "curl":
			for _, v := range append(values["-o"], values["--output"]...) {
				p.noteWrite(v)
			}
		case "wget":
			named := append(values["-O"], values["--output-document"]...)
			dirs := append(values["-P"], values["--directory-prefix"]...)
			for _, v := range append(named, dirs...) {
				p.noteWrite(v)
			}
			if len(named) == 0 && len(dirs) == 0 && !letters["--spider"] {
				p.noteWrite(inCwd)
			}
		case "tar":
			dirs := append(values["-C"], values["--directory"]...)
			if letters["-c"] || letters["--create"] {
				for _, v := range append(values["-f"], values["--file"]...) {
					p.noteWrite(v)
				}
			}
			if letters["-x"] || letters["--extract"] {
				for _, v := range dirs {
					p.noteWrite(v)
				}
				if len(dirs) == 0 {
					p.noteWrite(inCwd)
				}
			}
		}
	}
}

func startsWithDash(w parsedWord) bool {
	return len(w.parts) > 0 && w.parts[0].Kind == TmplLit && w.parts[0].Ch == '-' && w.text != "-"
}

// wordTail returns w without its first n bytes, which are fixed ASCII text.
func wordTail(w parsedWord, n int) parsedWord {
	w.text = w.text[n:]
	if n <= len(w.parts) {
		w.parts = w.parts[n:]
	}
	w.tilde = false
	return w
}

// optionValues collects the options of a command that checkOptionAllowList has
// already accepted: the value words by option name, the options seen, and the
// words that belong to no option.
func optionValues(args []parsedWord, spec optionAllowSpec) (values map[string][]parsedWord, seen map[string]bool, operands []parsedWord) {
	values, seen = map[string][]parsedWord{}, map[string]bool{}
	take := func(opt string, i int) {
		if i < len(args) {
			values[opt] = append(values[opt], args[i])
		}
	}
	for i := 0; i < len(args); i++ {
		w := args[i]
		if !w.dynamic && w.text == "--" {
			operands = append(operands, args[i+1:]...)
			break
		}
		legacy := spec.legacyFirst && i == 0 && !startsWithDash(w)
		if !legacy && !startsWithDash(w) {
			operands = append(operands, w)
			continue
		}
		if strings.HasPrefix(w.text, "--") {
			name, _, eq := strings.Cut(w.text, "=")
			seen[name] = true
			switch {
			case eq:
				values[name] = append(values[name], wordTail(w, len(name)+1))
			case spec.longReqArg[name]:
				i++
				take(name, i)
			}
			continue
		}
		letters := strings.TrimPrefix(w.text, "-")
		at := len(w.text) - len(letters)
		for j, r := range letters {
			opt := "-" + string(r)
			seen[opt] = true
			if !strings.ContainsRune(spec.shortReqArg, r) {
				continue
			}
			if legacy {
				i++
				take(opt, i)
				continue
			}
			if j+1 < len(letters) {
				values[opt] = append(values[opt], wordTail(w, at+j+1))
			} else {
				i++
				take(opt, i)
			}
			break
		}
	}
	return values, seen, operands
}

func programName(words []parsedWord) string { return filepath.Base(words[0].text) }
