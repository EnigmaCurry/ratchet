package bashgate

import (
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// ---------------------------------------------------------------------------
// Files that decide what a program runs
//
// git, ssh, curl and the others read settings from files, and several settings
// name a program to run; a file in a PATH folder replaces a program by name. A
// script that writes such a file and then starts the program gets past every
// option table, so writing one asks. This is a guard rail: only direct, literal
// ways of writing are found, namely redirections and the destinations of the
// common copying tools. See "known residuals" in docs/design.md for the rest.
//
// Most writes are judged at once. Some matter only next to another command, and
// that one can stand anywhere in the script, so they wait in pending until the
// whole script is read (settlePending).
// ---------------------------------------------------------------------------

const podHome = model.PodHome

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
	"p4-changelist": true, "p4-prepare-changelist": true, "p4-post-changelist": true, "p4-pre-submit": true,
}

// inPathDir reports whether p is or lies in a folder the shell looks for
// programs in. p is absolute and clean.
func inPathDir(p string) bool {
	for _, d := range model.PodPathDirs {
		if p == d || strings.HasPrefix(p, d+"/") {
			return true
		}
	}
	return false
}

// homePathDirs are the PATH folders below the home folder, without it.
var homePathDirs = func() (out []string) {
	for _, d := range model.PodPathDirs {
		if rest, ok := strings.CutPrefix(d, podHome+"/"); ok {
			out = append(out, rest)
		}
	}
	return out
}()

// namesHomePathDir is for paths whose start is not known: it looks for
// `go/bin` and the like anywhere in p.
func namesHomePathDir(p string) bool {
	p = "/" + path.Clean(p) + "/"
	for _, d := range homePathDirs {
		if strings.Contains(p, "/"+d+"/") {
			return true
		}
	}
	return false
}

// unknownStart begins the path of a folder that is known only in part.
const unknownStart = "/unknown/"

// decidesPrograms is the question asked of every written path.
func decidesPrograms(p string) bool {
	return isToolControlPath(p) || isSensitiveControlPath(p) || inPathDir(p) || strings.HasPrefix(p, unknownStart) && namesHomePathDir(p)
}

// decidesProgramsText is the same for a word that is not fixed text.
func decidesProgramsText(s string) bool {
	return isToolControlPath(s) || isSensitiveControlPath(s) || inPathDir(path.Clean(s)) || namesHomePathDir(s)
}

// holdsPathDir reports whether an unknown tree of files put at p could fill a
// PATH folder. /workspace itself is left out: unpacking there is everyday work,
// and that the archive can hold a home folder is a documented residual.
func holdsPathDir(p string) bool {
	if p == "/workspace" {
		return false
	}
	for _, d := range model.PodPathDirs {
		if p == "/" || strings.HasPrefix(d, p+"/") {
			return true
		}
	}
	return p == "/etc"
}

// isGitRepoFile matches the files that make any folder a git repository: git
// needs no `.git` in the name. Files below its objects, refs and info folders
// are left out, because ordinary projects have folders of those names.
func isGitRepoFile(p string) bool {
	switch path.Base(p) {
	case "HEAD", "config", "commondir", "gitdir":
		return true
	}
	return false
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
	if strings.HasPrefix(text, "~/") && len(w.parts) > 1 && w.parts[0].Kind == TmplStar && fixedText(w.parts[1:]) {
		return podHome + text[1:], false, true // dd of=~/x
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
	for name, value := range model.PodPathVars {
		if rest := strings.TrimPrefix(text, "$"+name); rest != text && (rest == "" || rest[0] == '/') {
			return value + rest, false, true
		}
	}
	if rest := strings.TrimPrefix(text, "$PWD"); rest != text && (rest == "" || rest[0] == '/') {
		return "." + rest, true, true
	}
	return "", false, false
}

func fixedText(parts []TmplAtom) bool {
	for _, a := range parts {
		if a.Kind != TmplLit {
			return false
		}
	}
	return true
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
			if decidesProgramsText(w.text) {
				p.dirs.add(path.Clean(unknownStart + w.text))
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
	if p.dirs.unknown && decidesProgramsText(target) {
		p.dirs.add(path.Clean(unknownStart + target))
	}
	if p.loopDepth > 0 {
		p.dirs.unknown = true // every pass starts where the last one ended
	}
}

// writeKind says what a write can do.
type writeKind uint8

const (
	writesContent writeKind = iota // puts content into the file, or files into the folder
	reaches                        // moves it away, or makes it reachable by another name
	writesNothing                  // makes empty things, removes, or changes modes: never asks
)

// noteWrite records that the script writes to w. Writing to a path that decides
// what programs run asks at once.
func (p *astExtractor) noteWrite(w parsedWord, kind writeKind) {
	if p.opaque || kind == writesNothing {
		return
	}
	if w.hasBrace && w.braces != nil {
		for _, b := range w.braces {
			p.noteWrite(b, kind)
		}
		return
	}
	target, relative, ok := fixedPath(w)
	if ok {
		p.notePath(target, relative, kind, w)
		return
	}
	if decidesProgramsText(w.text) || w.hasBrace && mentionsControlName(w.text) {
		p.failOpaque(controlWriteReason(w))
		return
	}
	if kind == writesContent {
		p.noteUnknownWrite()
	}
}

// inLoop runs check now and, when inside a loop, once more at the end of the
// loop: the next pass starts in the folders the last one went to.
func (p *astExtractor) inLoop(relative bool, check func()) {
	check()
	if relative && p.loopDepth > 0 && !p.replaying {
		cmd := p.current
		p.loopWrites = append(p.loopWrites, func() { p.current = cmd; check() })
	}
}

func (p *astExtractor) notePath(target string, relative bool, kind writeKind, w parsedWord) {
	p.inLoop(relative, func() {
		dirs := []string{""}
		if relative {
			dirs = append([]string{"."}, p.dirs.known...)
		}
		for _, d := range dirs {
			full := path.Join(d, target)
			if target == "" {
				full = ""
			}
			if decidesPrograms(full) {
				p.failOpaque(controlWriteReason(w))
				return
			}
			if kind == writesContent && isGitRepoFile(full) {
				p.waitFor(nextToGit, fmt.Sprintf("writes to %s, which git can take for its settings, next to %%s", escapePercent(echoWord(w, "a file"))))
			}
		}
		if relative && p.dirs.unknown {
			if namesHomePathDir(target) {
				p.failOpaque(controlWriteReason(w))
			} else if kind == writesContent {
				p.noteUnknownWrite()
			}
		}
	})
}

func escapePercent(s string) string { return strings.ReplaceAll(s, "%", "%%") }

// copied is one thing that a tool puts into a folder.
type copied struct {
	word parsedWord
	name string // "" when it is not known
	tree bool   // can be a folder, whose contents are not known
}

// noteInto records a destination that can be a folder, and the files that
// appear in it.
func (p *astExtractor) noteInto(dest parsedWord, things []copied) {
	if dest.hasBrace && dest.braces != nil {
		for _, b := range dest.braces {
			p.noteInto(b, things)
		}
		return
	}
	p.noteWrite(dest, writesContent)
	if p.opaque {
		return
	}
	target, relative, ok := fixedPath(dest)
	if !ok {
		for _, c := range things {
			if c.name != "" && decidesPrograms(path.Join(unknownStart, c.name)) {
				p.failOpaque(controlWriteReason(c.word))
				return
			}
		}
		return
	}
	p.inLoop(relative, func() {
		dirs := []string{path.Clean(target)}
		if relative {
			dirs = nil
			for _, d := range p.dirs.known {
				dirs = append(dirs, path.Join(d, target))
			}
		}
		for _, d := range dirs {
			for _, c := range things {
				p.noteCopied(d, c)
				if p.opaque {
					return
				}
			}
		}
	})
}

// alwaysThere are folders that exist, so that `cp -r x ~` makes ~/x.
var alwaysThere = map[string]bool{podHome: true, "/workspace": true, "/": true, "/usr": true, "/usr/local": true, "/etc": true}

func (p *astExtractor) noteCopied(dir string, c copied) {
	full := ""
	if c.name != "" {
		full = path.Join(dir, c.name)
		if decidesPrograms(full) {
			p.failOpaque(controlWriteReason(c.word))
			return
		}
		if isGitRepoFile(full) {
			p.waitFor(nextToGit, fmt.Sprintf("puts %s where git can take it for its settings, next to %%s", escapePercent(echoWord(c.word, "a file"))))
		}
	} else if dir == podHome {
		p.waitFor(nextToChecked, "puts files whose names are not known into the home folder, next to %s, which reads settings from there")
	}
	if c.tree && (full != "" && holdsPathDir(full) || holdsPathDir(dir) && !(full != "" && alwaysThere[dir])) {
		p.waitFor(nextToAny, fmt.Sprintf("puts a folder with unknown contents at %s, which holds folders the shell looks for programs in, next to %%s", dir))
	}
}

func mentionsControlName(s string) bool {
	for name := range controlNames {
		if strings.Contains(s, name) {
			return true
		}
	}
	for _, d := range model.PodPathDirs {
		if strings.Contains(s, d) {
			return true
		}
	}
	for _, d := range homePathDirs {
		if strings.Contains(s, d) {
			return true
		}
	}
	return strings.Contains(s, ".config")
}

func controlWriteReason(w parsedWord) string {
	return fmt.Sprintf("writes to %s, which can decide what programs like git, ssh or the shell run", echoWord(w, "a settings file"))
}

const unknownWriteReason = "writes to a place that is only known when it runs, next to %s, which reads settings from files; write the path out"

func (p *astExtractor) noteUnknownWrite() { p.waitFor(nextToChecked, unknownWriteReason) }

// neighbour is the other command that makes a write matter.
type neighbour uint8

const (
	nextToChecked neighbour = iota // a program with an option table
	nextToGit
	nextToChmod
	nextToAny // any program found through PATH
	neighbours
)

// pendingWrite asks when a matching command stands anywhere else in the script,
// or when it is in a loop itself.
type pendingWrite struct {
	by     int // number of the command that writes, 0 for a redirection
	inLoop bool
	reason string // with a %s for the other command
}

// seenPrograms remembers enough to answer "is there another one than mine?".
type seenPrograms struct {
	first     int
	firstName string
	otherName string
}

func (p *astExtractor) waitFor(n neighbour, reason string) {
	w := pendingWrite{p.current, p.loopDepth > 0 || p.replaying, reason}
	list := p.pending[n]
	if k := len(list); k > 0 && list[k-1].by == w.by && list[k-1].inLoop == w.inLoop {
		return
	}
	p.pending[n] = append(list, w)
}

// noteProgram numbers a command and records what it is next to.
func (p *astExtractor) noteProgram(prog string) {
	p.commandNumber++
	p.current = p.commandNumber
	see := func(n neighbour) {
		switch s := &p.seen[n]; {
		case s.first == 0:
			s.first, s.firstName = p.current, prog
		case s.otherName == "":
			s.otherName = prog
		}
	}
	if readsSettings(prog) {
		see(nextToChecked)
	}
	if prog == "git" {
		see(nextToGit)
	}
	if prog == "chmod" {
		see(nextToChmod)
	}
	if !allowedBuiltins[prog] {
		see(nextToAny)
	}
}

// allowedBuiltins are the readable commands bash runs without looking for a file.
var allowedBuiltins = map[string]bool{"cd": true, "echo": true, "pwd": true, "true": true, "false": true, ":": true, "exit": true, "return": true, "test": true, "[": true, "printf": true, "export": true}

func (p *astExtractor) settlePending() {
	for n := range p.pending {
		seen := p.seen[n]
		if seen.first == 0 {
			continue
		}
		for _, w := range p.pending[n] {
			switch {
			case seen.first != w.by || w.inLoop:
				p.failOpaque(fmt.Sprintf(w.reason, seen.firstName))
			case seen.otherName != "":
				p.failOpaque(fmt.Sprintf(w.reason, seen.otherName))
			}
		}
	}
}

func readsSettings(prog string) bool {
	if _, ok := transportOptionAllowLists[prog]; ok {
		return true
	}
	_, ok := cliGlobalFlagTables[prog]
	return ok
}

// fileTools change the files they are given: every operand counts.
var fileTools = map[string]writeKind{
	"tee": writesContent, "patch": writesContent,
	"touch": writesNothing, "mkdir": writesNothing, "truncate": writesNothing, "chmod": writesNothing, "chown": writesNothing, "chgrp": writesNothing,
	"rm": writesNothing, "rmdir": writesNothing, "unlink": writesNothing, "shred": writesNothing,
}

// copyTools put their sources into the last operand or a folder named by option.
var copyTools = map[string]bool{"cp": true, "mv": true, "ln": true, "install": true, "rsync": true, "scp": true, "sftp": true}

// here is the current folder as a destination.
func here() parsedWord { return staticWord(".") }

// noteToolWrites records what a command writes through its arguments. curl's
// and wget's options that let the server choose the name are in no table, so
// they ask before this is reached.
func (p *astExtractor) noteToolWrites(prog string, words []parsedWord) {
	args := words[1:]
	if kind, ok := fileTools[prog]; ok {
		plain := false
		for _, w := range args {
			if !plain && !w.dynamic && w.text == "--" {
				plain = true
			} else if plain || !startsWithDash(w) {
				p.noteWrite(w, kind)
				if prog == "touch" || prog == "truncate" {
					p.noteEmptyProgram(prog, w)
				}
			}
		}
		return
	}
	if copyTools[prog] {
		p.noteCopy(prog, args)
		return
	}
	switch prog {
	case "dd":
		for _, w := range args {
			if strings.HasPrefix(w.text, "of=") {
				p.noteWrite(wordTail(w, 3), writesContent)
			} else if w.unquoted || w.hasMultiWordParam || w.dynamic && len(w.parts) > 0 && w.parts[0].Kind == TmplStar {
				p.noteUnknownWrite()
			}
		}
	case "curl":
		values, _, _ := optionValues(args, transportOptionAllowLists[prog])
		for _, v := range append(values["-o"], values["--output"]...) {
			p.noteWrite(v, writesContent)
			if strings.Contains(v.text, "#") {
				p.noteUnknownWrite() // `#1` stands for a part of the URL
			}
		}
	case "wget":
		values, seen, urls := optionValues(args, transportOptionAllowLists[prog])
		named := append(values["-O"], values["--output-document"]...)
		dirs := append(values["-P"], values["--directory-prefix"]...)
		for _, v := range named {
			p.noteWrite(v, writesContent)
		}
		if len(named) > 0 || seen["--spider"] {
			return
		}
		var things []copied
		for _, u := range urls {
			things = append(things, copied{word: u, name: urlFileName(u)})
		}
		if len(dirs) == 0 {
			dirs = append(dirs, here())
		}
		for _, d := range dirs {
			p.noteInto(d, things)
		}
	case "tar":
		values, seen, _ := optionValues(args, transportOptionAllowLists[prog])
		if seen["-c"] || seen["--create"] {
			for _, v := range append(values["-f"], values["--file"]...) {
				p.noteWrite(v, writesContent)
			}
		}
		if seen["-x"] || seen["--extract"] {
			p.noteUnpack(append(values["-C"], values["--directory"]...))
		}
	case "unzip":
		var dirs []parsedWord
		for i, w := range args {
			if at := strings.IndexByte(w.text, 'd'); startsWithDash(w) && at > 0 {
				if at+1 < len(w.text) {
					dirs = append(dirs, wordTail(w, at+1))
				} else if i+1 < len(args) {
					dirs = append(dirs, args[i+1])
				}
			}
		}
		p.noteUnpack(dirs)
	case "git":
		p.noteGitClone(args)
	case "go", "cargo":
		p.noteInstall(prog, args)
	}
}

// noteEmptyProgram is for an empty file in a PATH folder: once executable, it
// replaces a program by one that does nothing and reports success. A new file
// needs a chmod for that, a program that is emptied is executable already.
func (p *astExtractor) noteEmptyProgram(prog string, w parsedWord) {
	with := nextToChmod
	if prog == "truncate" {
		with = nextToAny
	}
	for _, b := range expandBraceWords([]parsedWord{w}) {
		target, relative, ok := fixedPath(b)
		if !ok {
			continue
		}
		p.inLoop(relative, func() {
			dirs := []string{""}
			if relative {
				dirs = p.dirs.known
			}
			for _, d := range dirs {
				if full := path.Join(d, target); inPathDir(full) || strings.HasPrefix(full, unknownStart) && namesHomePathDir(full) {
					p.waitFor(with, fmt.Sprintf("empties %s in a folder the shell looks for programs in, next to %%s; an empty program does nothing and reports success", escapePercent(echoWord(b, "a file"))))
				}
			}
		})
	}
}

// noteUnpack records an archive unpacked into dirs, or into the current folder.
// tar reads a second -C from the folder of the first.
func (p *astExtractor) noteUnpack(dirs []parsedWord) {
	contents := []copied{{word: staticWord("an archive"), tree: true}}
	if len(dirs) == 0 {
		dirs = []parsedWord{here()}
	}
	joined := ""
	for _, d := range dirs {
		p.noteInto(d, contents)
		if target, relative, ok := fixedPath(d); ok {
			if !relative {
				joined = ""
			}
			if joined = path.Join(joined, target); joined != path.Clean(target) {
				p.noteInto(staticWord(joined), contents)
			}
		}
	}
}

// noteCopy reads the arguments of a copying tool.
func (p *astExtractor) noteCopy(prog string, args []parsedWord) {
	var operands, folders []parsedWord
	recursive := prog == "mv" || prog == "ln" // a folder as a whole
	onlyFolders, wholePath := false, false
	if spec, ok := transportOptionAllowLists[prog]; ok {
		var seen map[string]bool
		_, seen, operands = optionValues(args, spec)
		recursive = seen["-a"] || seen["--archive"] || seen["-r"]
	} else {
		plain := false
		for i := 0; i < len(args); i++ {
			w := args[i]
			long := strings.HasPrefix(w.text, "--")
			switch {
			case plain || !startsWithDash(w):
				operands = append(operands, w)
			case !w.dynamic && w.text == "--":
				plain = true
			case long:
				name, _, eq := strings.Cut(w.text, "=")
				switch {
				case strings.HasPrefix(name, "--t") && eq:
					folders = append(folders, wordTail(w, len(name)+1))
				case strings.HasPrefix(name, "--t") && i+1 < len(args):
					i++
					folders = append(folders, args[i])
				case strings.HasPrefix(name, "--d") && prog == "install":
					onlyFolders = true
				case strings.HasPrefix(name, "--r"), strings.HasPrefix(name, "--a"):
					recursive = true
				case strings.HasPrefix(name, "--p"):
					wholePath = true // cp --parents
				}
			default:
				recursive = recursive || prog == "cp" && strings.ContainsAny(w.text, "rRa")
				onlyFolders = onlyFolders || prog == "install" && strings.Contains(w.text, "d")
				// The value may belong to a letter before the t (-St): both readings count.
				if at := strings.IndexByte(w.text, 't'); at > 0 {
					if at+1 < len(w.text) {
						folders = append(folders, wordTail(w, at+1))
					} else if i+1 < len(args) {
						folders = append(folders, args[i+1])
					}
				}
			}
		}
	}
	operands = expandBraceWords(operands)
	if onlyFolders {
		return // install -d
	}
	sources := operands
	if len(folders) == 0 {
		switch {
		case len(operands) == 0:
			return
		case len(operands) == 1:
			if prog != "ln" && prog != "sftp" {
				return
			}
			folders = []parsedWord{here()} // `ln -s DIR/NAME` makes ./NAME
		default:
			dest := operands[len(operands)-1]
			sources = operands[:len(operands)-1]
			if (prog == "rsync" || prog == "scp") && isRemotePath(dest) {
				return
			}
			folders = []parsedWord{dest}
		}
	}
	var things []copied
	unsure := false
	for _, src := range sources {
		if prog == "mv" || prog == "ln" {
			p.noteWrite(src, reaches) // moved away, or reachable by another name
		}
		unsure = unsure || src.unquoted || src.hasMultiWordParam
		c := copied{word: src, name: sourceName(prog, src), tree: recursive}
		if prog == "rsync" && strings.HasSuffix(src.text, "/") {
			c.name = "" // the contents, not the folder
		}
		things = append(things, c)
		if target, _, ok := fixedPath(src); wholePath && ok {
			things = append(things, copied{word: src, name: strings.TrimPrefix(path.Clean("/"+target), "/"), tree: recursive})
		}
	}
	if unsure && !p.opaque {
		// An unquoted $X can be several words or none, so the last word may not be the destination.
		p.noteUnknownWrite()
	}
	for _, f := range folders {
		p.noteInto(f, things)
	}
}

// isRemotePath is for HOST:PATH as rsync and scp read it.
func isRemotePath(w parsedWord) bool {
	host, _, colon := strings.Cut(w.text, ":")
	return colon && !w.dynamic && !strings.Contains(host, "/")
}

// sourceName returns the name a copied file gets, or "".
func sourceName(prog string, w parsedWord) string {
	remote := prog == "rsync" || prog == "scp" || prog == "sftp"
	name := lastFixedPart(w)
	if remote {
		name = name[strings.LastIndexByte(name, ':')+1:]
		if strings.ContainsAny(name, "*?[{\\") {
			return "" // the other side expands it
		}
	}
	if name == "." || name == ".." || name == "~" {
		return ""
	}
	return name
}

// urlFileName returns the file name wget makes from a URL, or "".
func urlFileName(w parsedWord) string {
	name := lastFixedPart(w)
	if at := strings.IndexAny(name, "?#"); at >= 0 {
		name = name[:at]
	}
	if plain, err := url.PathUnescape(name); err == nil {
		name = path.Base(plain)
	}
	if name == "." || name == "/" {
		return ""
	}
	return name
}

// lastFixedPart returns the part of w after its last slash if it is fixed text.
func lastFixedPart(w parsedWord) string {
	end := len(w.parts)
	for end > 0 && w.parts[end-1].Kind == TmplLit && w.parts[end-1].Ch == '/' {
		end--
	}
	at := end
	for at > 0 && w.parts[at-1].Kind == TmplLit && w.parts[at-1].Ch != '/' {
		at--
	}
	if at > 0 && w.parts[at-1].Kind != TmplLit {
		return ""
	}
	var b strings.Builder
	for _, a := range w.parts[at:end] {
		b.WriteRune(a.Ch)
	}
	return b.String()
}

// noteGitClone records the folder `git clone` makes. A cloned folder that is
// itself read as settings (~/.config/git) or as programs asks.
func (p *astExtractor) noteGitClone(args []parsedWord) {
	base, baseOK, sub := staticWord("."), true, -1
	for i := 0; i < len(args) && sub < 0; i++ {
		switch {
		case args[i].text == "-C" && i+1 < len(args):
			i++
			joined, ok := joinWords(base, args[i])
			base, baseOK = joined, baseOK && ok
		case !startsWithDash(args[i]):
			sub = i
		}
	}
	if sub < 0 || args[sub].text != "clone" {
		return
	}
	_, _, operands := optionValues(args[sub+1:], *gitSubcommandAllowLists["clone"].bare)
	if len(operands) == 0 {
		return
	}
	var dest parsedWord
	if len(operands) > 1 {
		dest = operands[1]
	} else {
		name := lastFixedPart(operands[0])
		name = strings.TrimSuffix(name[strings.LastIndexByte(name, ':')+1:], ".git")
		if name == "" {
			if baseOK {
				p.noteInto(base, []copied{{word: operands[0]}})
			}
			return
		}
		dest = staticWord(name)
	}
	if decidesProgramsText(dest.text) {
		p.failOpaque(controlWriteReason(dest))
		return
	}
	dest, ok := joinWords(base, dest)
	if !ok || !baseOK {
		p.noteUnknownWrite()
		return
	}
	target, relative, _ := fixedPath(dest)
	p.notePath(target, relative, reaches, dest)
	if relative && p.dirs.unknown {
		p.noteUnknownWrite()
	}
	p.inLoop(relative, func() {
		dirs := []string{""}
		if relative {
			dirs = p.dirs.known
		}
		for _, d := range dirs {
			full := path.Join(d, target)
			if full == podHome {
				p.failOpaque(controlWriteReason(dest))
				return
			}
			p.noteCopied(full, copied{word: dest, name: "", tree: true})
		}
	})
}

// joinWords returns dir/w as one fixed path.
func joinWords(dir, w parsedWord) (parsedWord, bool) {
	d, _, ok1 := fixedPath(dir)
	t, relative, ok2 := fixedPath(w)
	if !ok1 || !ok2 {
		return w, false
	}
	if relative {
		t = path.Join(d, t)
	}
	return staticWord(t), true
}

// noteInstall is for `go install` and `cargo install`, which put programs into a
// PATH folder unless told otherwise. That is their purpose, so it asks only when
// the script goes on to run something. GOBIN and CARGO_* ask when they are set.
func (p *astExtractor) noteInstall(prog string, args []parsedWord) {
	at := -1
	for i, w := range args {
		if !w.dynamic && w.text == "install" {
			at = i
			break
		}
	}
	if at < 0 {
		return
	}
	rooted := false
	for i, w := range args {
		if prog != "cargo" {
			break
		}
		switch {
		case !w.dynamic && w.text == "--list":
			return
		case strings.HasPrefix(w.text, "--root="):
			w, rooted = wordTail(w, len("--root=")), true
		case !w.dynamic && w.text == "--root" && i+1 < len(args):
			w, rooted = args[i+1], true
		default:
			continue
		}
		root, relative, ok := fixedPath(w)
		if !ok {
			p.noteWrite(w, writesContent)
			continue
		}
		p.notePath(path.Join(root, "bin"), relative, writesContent, w)
	}
	if !rooted {
		p.waitFor(nextToAny, "installs programs into a folder the shell looks for programs in, next to %s")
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
