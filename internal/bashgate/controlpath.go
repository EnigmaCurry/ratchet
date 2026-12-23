package bashgate

import (
	"fmt"
	"path"
	"path/filepath"
	"regexp"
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

// gatePaths are the folders of the Pod whose command is judged.
type gatePaths struct {
	home     string
	dirs     []string // on PATH, absolute and clean
	relative []string // PATH entries that count from the current folder, "." included
	below    []string // PATH folders below a home folder, without it
	settings []string // folders whose files decide what programs run
	vars     map[string]string
	shared   bool // /workspace holds PATH folders outside of the home folder
}

var defaultPaths = newGatePaths(model.PodPathsFor(nil, nil))

// podEnvs are the variables the owner gave the Pod and the bot.
type podEnvs struct{ pod, bot map[string]string }

func gatePathsFor(env podEnvs) *gatePaths {
	if len(env.pod) == 0 && len(env.bot) == 0 {
		return defaultPaths
	}
	return newGatePaths(model.PodPathsFor(env.pod, env.bot))
}

func newGatePaths(m model.PodPaths) *gatePaths {
	g := &gatePaths{home: m.Home, vars: m.Vars}
	for _, d := range m.Dirs {
		if d == "~" || strings.HasPrefix(d, "~/") {
			d = m.Home + d[1:] // bash looks there too
		}
		d = path.Clean(d) // an empty entry is the current folder
		if !strings.HasPrefix(d, "/") {
			g.relative = append(g.relative, d)
			continue
		}
		g.dirs = append(g.dirs, d)
		inHome := false
		for _, h := range []string{m.Home, podHome} {
			if rest, ok := strings.CutPrefix(d, h+"/"); ok && rest != "" {
				g.below = append(g.below, rest)
				inHome = true
			}
		}
		g.shared = g.shared || !inHome && strings.HasPrefix(d, "/workspace/")
	}
	for _, name := range []string{"MISE_DATA_DIR", "MISE_CONFIG_DIR"} {
		if d := path.Clean(m.Vars[name]); strings.HasPrefix(d, "/") && d != "/" {
			g.settings = append(g.settings, d)
		}
	}
	return g
}

func (p *astExtractor) paths() *gatePaths {
	if p.podPaths == nil {
		return defaultPaths
	}
	return p.podPaths
}

// isHome also accepts the default: programs that ask the system for the home
// folder, such as ssh, do not look at HOME.
func (g *gatePaths) isHome(p string) bool { return p == g.home || p == podHome }

func within(p, dir string) bool {
	return p == dir || dir == "/" || strings.HasPrefix(p, dir+"/")
}

// inPathDir reports whether full is or lies in a folder the shell looks for
// programs in. full is absolute and clean.
func (p *astExtractor) inPathDir(full string) bool {
	g := p.paths()
	for _, d := range g.dirs {
		if within(full, d) {
			return true
		}
	}
	for _, rel := range g.relative {
		for _, d := range p.dirs.known {
			if d = path.Join(d, rel); path.Dir(full) == d || full == d && rel != "." {
				return true
			}
		}
	}
	return false
}

// namesHomePathDir is for paths whose start is not known: it looks for
// `go/bin` and the like anywhere in s.
func (g *gatePaths) namesHomePathDir(s string) bool {
	s = "/" + path.Clean(s) + "/"
	for _, d := range g.below {
		if strings.Contains(s, "/"+d+"/") {
			return true
		}
	}
	return false
}

// unknownStart begins the path of a folder that is known only in part.
const unknownStart = "/unknown/"

// isProgramPlace is for a file that replaces a program.
func (p *astExtractor) isProgramPlace(full string) bool {
	return p.inPathDir(full) || strings.HasPrefix(full, unknownStart) && p.paths().namesHomePathDir(full)
}

func (p *astExtractor) isSettingsPath(full string) bool {
	if isToolControlPath(full) || isSensitiveControlPath(full) {
		return true
	}
	g := p.paths()
	if rest, ok := strings.CutPrefix(full, g.home+"/"); ok && g.home != podHome && isSensitiveControlPath("~/"+rest) {
		return true
	}
	for _, d := range g.settings {
		if within(full, d) {
			return true
		}
	}
	return false
}

// decidesPrograms is the question asked of every written path.
func (p *astExtractor) decidesPrograms(full string) bool {
	return p.isSettingsPath(full) || p.isProgramPlace(full)
}

// decidesProgramsText is the same for a word that is not fixed text.
func (p *astExtractor) decidesProgramsText(s string) bool {
	return isToolControlPath(s) || isSensitiveControlPath(s) || strings.HasPrefix(s, "/") && p.inPathDir(path.Clean(s)) || p.paths().namesHomePathDir(s)
}

// holdsPathDir reports whether an unknown tree of files put at full could fill
// a PATH folder. /workspace itself is left out unless the Pod's PATH has a
// folder of its own there: unpacking there is everyday work, and that the
// archive can hold a home folder is a documented residual.
func (g *gatePaths) holdsPathDir(full string) bool {
	if full == "/workspace" {
		return g.shared
	}
	for _, d := range g.dirs {
		if full == "/" || strings.HasPrefix(d, full+"/") {
			return true
		}
	}
	return full == "/etc"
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

func (g *gatePaths) startDir(cwd string) workDirs {
	cwd = strings.TrimSpace(cwd)
	switch {
	case cwd == "":
		return workDirs{known: []string{"/workspace"}}
	case strings.HasPrefix(cwd, "/"):
		return workDirs{known: []string{path.Clean("/" + strings.TrimLeft(cwd, "/"))}}
	case cwd == "~" || strings.HasPrefix(cwd, "~/"):
		return workDirs{known: []string{path.Clean(g.home + cwd[1:])}, unknown: true}
	}
	return workDirs{known: []string{path.Join("/workspace", cwd)}, unknown: true}
}

// fixedPath returns the path of a word whose only unknown part is a leading
// ~, $PWD or a variable such as $HOME that has the same value in the whole Pod.
func (p *astExtractor) fixedPath(w parsedWord) (full string, relative, ok bool) {
	base, rest, relative, ok := p.pathStart(w)
	if !ok || !fixedText(rest) {
		return "", false, false
	}
	return base + atomText(rest), relative, true
}

// pathStart splits a word into a known start and the rest.
func (p *astExtractor) pathStart(w parsedWord) (base string, rest []TmplAtom, relative, ok bool) {
	if w.hasBrace {
		return "", nil, false, false
	}
	g := p.paths()
	if w.tilde {
		return g.home, w.parts[1:], false, true
	}
	if len(w.parts) == 0 {
		return "", nil, true, true
	}
	if w.parts[0].Kind == TmplLit {
		return "", w.parts, w.parts[0].Ch != '/', true
	}
	slash := len(w.parts) == 1 || w.parts[1].Kind == TmplLit && w.parts[1].Ch == '/'
	if !slash {
		return "", nil, false, false
	}
	if w.text == "~" || strings.HasPrefix(w.text, "~/") {
		return g.home, w.parts[1:], false, true // dd of=~/x
	}
	for name, value := range g.vars {
		if r := strings.TrimPrefix(w.text, "$"+name); r != w.text && (r == "" || r[0] == '/') {
			return value, w.parts[1:], !strings.HasPrefix(value, "/"), true
		}
	}
	if r := strings.TrimPrefix(w.text, "$PWD"); r != w.text && (r == "" || r[0] == '/') {
		return ".", w.parts[1:], true, true
	}
	return "", nil, false, false
}

func atomText(parts []TmplAtom) string {
	var b strings.Builder
	for _, a := range parts {
		b.WriteRune(a.Ch)
	}
	return b.String()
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
	if p.loopDepth > 0 && !p.replaying {
		p.loopCds = append(p.loopCds, words)
	}
	if len(words) == 1 {
		p.dirs.add(p.paths().home)
		return
	}
	if len(words) == 2 && !words[1].dynamic && words[1].text == "-" {
		return // back to a folder that is in the list already
	}
	target, relative, ok := "", false, false
	if len(words) == 2 {
		target, relative, ok = p.fixedPath(words[1])
	}
	if !ok || strings.HasPrefix(target, "-") {
		for _, w := range words[1:] {
			if p.decidesProgramsText(w.text) {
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
	if p.dirs.unknown && p.decidesProgramsText(target) {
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
	target, relative, ok := p.fixedPath(w)
	if ok {
		p.notePath(target, relative, kind, w)
		return
	}
	if p.decidesProgramsText(w.text) || w.hasBrace && p.mentionsControlName(w.text) {
		p.failOpaque(controlWriteReason(w))
		return
	}
	if kind != writesContent {
		return
	}
	p.inLoop(true, func() {
		if p.canReachPrograms(w) {
			p.failOpaque(fmt.Sprintf("writes to %s, which could name a settings file or a program once it is expanded; write the path out", echoWord(w, "a place that is only known when it runs")))
			return
		}
		p.noteUnknownWrite()
	})
}

// canReachPrograms is for a word with a wildcard or variable: it reports whether
// the fixed text in front leads into the home folder, a PATH folder or a
// settings folder, or a wildcard can match one of these.
func (p *astExtractor) canReachPrograms(w parsedWord) bool {
	g := p.paths()
	if w.hasBrace {
		for name := range g.vars {
			if strings.Contains(w.text, "$"+name) {
				return true
			}
		}
		return strings.Contains(w.text, "~") || strings.Contains(w.text, g.home) || strings.Contains(w.text, podHome)
	}
	base, rest, relative, ok := p.pathStart(w)
	if !ok {
		// Any name at all. In a PATH folder that is a program.
		for _, d := range p.dirs.known {
			if p.isProgramPlace(path.Join(d, "x")) {
				return true
			}
		}
		return false
	}
	at := 0
	for at < len(rest) && rest[at].Kind == TmplLit {
		at++
	}
	dir := base + atomText(rest[:at])
	dir = dir[:strings.LastIndexByte(dir, '/')+1]
	reaches := func(full string, named bool) bool {
		return p.decidesPrograms(full) || named && (within(full, g.home) || within(full, podHome) || full != "/" && g.holdsPathDir(full))
	}
	if !relative {
		if reaches(path.Clean(dir), true) {
			return true
		}
		return w.hasUnquotedGlob && p.globReaches(base, rest)
	}
	for _, d := range p.dirs.known {
		if reaches(path.Join(d, dir), dir != "" && path.Clean(dir) != ".") || p.isProgramPlace(path.Join(d, dir, "x")) {
			return true
		}
		if w.hasUnquotedGlob && p.globReaches(path.Join(d, base)+"/", rest) {
			return true
		}
	}
	return false
}

// globReaches matches a wildcard path with the home and PATH folders, one
// component at a time.
func (p *astExtractor) globReaches(base string, rest []TmplAtom) bool {
	var b strings.Builder
	b.WriteString(EscapeGlobLiteral(base))
	for _, a := range rest {
		if a.Kind == TmplLit {
			b.WriteString(EscapeGlobLiteral(string(a.Ch)))
		} else {
			b.WriteByte('*')
		}
	}
	pattern := strings.Split(strings.Trim(b.String(), "/"), "/")
	g := p.paths()
	for _, d := range append([]string{g.home, podHome}, g.dirs...) {
		comps := strings.Split(strings.Trim(d, "/"), "/")
		if len(pattern) < len(comps) {
			continue
		}
		all := true
		for i, c := range comps {
			all = all && MatchGlob(pattern[i], c)
		}
		if all {
			return true
		}
	}
	return false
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
			if p.decidesPrograms(full) {
				p.failOpaque(controlWriteReason(w))
				return
			}
			if kind == writesContent && isGitRepoFile(full) {
				p.waitFor(nextToGit, fmt.Sprintf("writes to %s, which git can take for its settings, next to %%s", escapePercent(echoWord(w, "a file"))))
			}
		}
		if relative && p.dirs.unknown {
			if p.paths().namesHomePathDir(target) {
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
	// anyName: the unknown name is chosen by the command's text or by a server,
	// so it can also be a settings file of a bare repository.
	anyName bool
}

// noteInto records a destination that can be a folder, and the files that
// appear in it. isFolder says that it is one, not perhaps a new file name.
func (p *astExtractor) noteInto(dest parsedWord, things []copied, isFolder bool) {
	if dest.hasBrace && dest.braces != nil {
		for _, b := range dest.braces {
			p.noteInto(b, things, isFolder)
		}
		return
	}
	p.noteWrite(dest, writesContent)
	if p.opaque {
		return
	}
	isFolder = isFolder || strings.HasSuffix(dest.text, "/")
	target, relative, ok := p.fixedPath(dest)
	if !ok {
		for _, c := range things {
			if c.name != "" || c.anyName {
				p.noteCopied(unknownStart, c, true)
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
		if !p.guess(len(dirs) * len(things)) {
			return
		}
		for _, d := range dirs {
			for _, c := range things {
				p.noteCopied(d, c, isFolder)
				if p.opaque {
					return
				}
			}
		}
	})
}

// alwaysThere is for folders that exist, so that `cp -r x ~` makes ~/x.
func (g *gatePaths) alwaysThere(dir string) bool {
	switch dir {
	case "/workspace", "/", "/usr", "/usr/local", "/etc":
		return true
	}
	return g.isHome(dir)
}

func (p *astExtractor) noteCopied(dir string, c copied, isFolder bool) {
	g := p.paths()
	full := ""
	if c.name != "" {
		full = path.Join(dir, c.name)
		if p.decidesPrograms(full) {
			if isFolder || g.alwaysThere(dir) {
				p.failOpaque(controlWriteReason(c.word))
				return
			}
			n := nextToChecked
			if p.isProgramPlace(full) {
				n = nextToAny
			}
			p.waitFor(n, namedReason(c.word))
		} else if isGitRepoFile(full) {
			p.waitFor(nextToGit, namedReason(c.word))
		}
	} else if c.anyName {
		p.waitFor(nextToGit, "writes a file whose name is not known, which could be a settings file, next to %s")
	}
	if c.name == "" && g.isHome(dir) {
		p.waitFor(nextToChecked, "puts files whose names are not known into the home folder, next to %s, which reads settings from there")
	}
	if c.tree && (full != "" && g.holdsPathDir(full) || g.holdsPathDir(dir) && !(full != "" && g.alwaysThere(dir))) {
		p.waitFor(nextToAny, fmt.Sprintf("puts a folder with unknown contents at %s, which holds folders the shell looks for programs in, next to %%s", escapePercent(dir)))
	}
}

// namedReason is for a word that is a settings file or program by its name, in a
// command that perhaps only reads it.
func namedReason(w parsedWord) string {
	return fmt.Sprintf("names %s, a settings file or program by its name, next to %%s; the gate cannot tell which word of the command is written", escapePercent(echoWord(w, "a file")))
}

// noteNamed is for a word that a writing command should only read.
func (p *astExtractor) noteNamed(w parsedWord) {
	for _, b := range expandBraceWords([]parsedWord{w}) {
		target, relative, ok := p.fixedPath(b)
		if !ok || target == "" {
			continue
		}
		p.inLoop(relative, func() {
			dirs := []string{""}
			if relative {
				dirs = p.dirs.known
			}
			for _, d := range dirs {
				switch full := path.Join(d, target); {
				case p.isProgramPlace(full):
					p.waitFor(nextToAny, namedReason(b))
				case p.isSettingsPath(full):
					p.waitFor(nextToChecked, namedReason(b))
				case isGitRepoFile(full):
					p.waitFor(nextToGit, namedReason(b))
				}
			}
		})
	}
}

func (p *astExtractor) mentionsControlName(s string) bool {
	for name := range controlNames {
		if strings.Contains(s, name) {
			return true
		}
	}
	for _, list := range [][]string{p.paths().dirs, p.paths().below, p.paths().settings} {
		for _, d := range list {
			if strings.Contains(s, d) {
				return true
			}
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
	if p.dashValue && p.optionWord != nil {
		p.failOpaque(fmt.Sprintf("gives a command that writes files %s, while a variable in the script has a value that begins with '-'; it can be read as an option", echoWord(*p.optionWord, "a variable")))
	}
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

// emptyingTools put no content anywhere: they make empty things, remove, or
// change modes. Only an empty program matters, see noteEmptyProgram.
var emptyingTools = map[string]bool{
	"touch": true, "mkdir": true, "truncate": true, "chmod": true, "chown": true, "chgrp": true, "rm": true, "rmdir": true, "unlink": true, "shred": true,
}

// here is the current folder as a destination.
func here() parsedWord { return staticWord(".") }

// maxGuesses limits the combinations of file, name ending and folder that are
// looked at for one script.
const maxGuesses = 100000

// guess counts n combinations and reports whether to go on.
func (p *astExtractor) guess(n int) bool {
	if p.guesses += n; p.guesses > maxGuesses {
		p.failOpaque("command names too many files and folders to read safely")
	}
	return !p.opaque
}

// writerCommand is a command of a writing program, read by its option table.
type writerCommand struct {
	operands []parsedWord
	values   map[string][]parsedWord
	seen     map[string]bool
	all      []parsedWord // every word that is or can hold a path: operands and values
	sure     bool         // every option is in the table
}

const splittingChars = " \t\n*?[\\"

// severalWords reports whether bash can make no word or more than one of w. In a
// writing command that moves every word behind it to another place.
// $HOME, $PWD and the like count as one when their value has nothing to split.
func (p *astExtractor) severalWords(w parsedWord) bool {
	several := w.unquoted || w.hasUnquotedExp
	if several && !w.hasUnquotedGlob {
		if target, relative, ok := p.fixedPath(w); ok {
			several = strings.ContainsAny(target, splittingChars)
			if relative {
				several = several || p.dirs.unknown || p.loopDepth > 0 || strings.ContainsAny(strings.Join(p.dirs.known, ""), splittingChars)
			}
		}
	}
	return several || w.hasBrace || w.hasMultiWordParam || w.hasUnquotedGlob
}

// readWriter reads args by spec. A word with an option that is not in the table
// makes the reading unsure: then nobody knows which word is the destination.
func (p *astExtractor) readWriter(args []parsedWord, spec optionAllowSpec) (c writerCommand) {
	c = writerCommand{values: map[string][]parsedWord{}, seen: map[string]bool{}, sure: true}
	args = expandBraceWords(args)
	for _, w := range args {
		c.sure = c.sure && !p.severalWords(w)
	}
	value := func(opt string, w parsedWord) {
		c.values[opt] = append(c.values[opt], w)
		c.all = append(c.all, w)
	}
	// bash leaves the ~ of `-d~/go` alone; the home folder is meant all the same.
	attached := func(w parsedWord, n int) []parsedWord {
		w = wordTail(w, n)
		if len(w.parts) == 0 || w.parts[0].Kind != TmplLit || w.text != "~" && !strings.HasPrefix(w.text, "~/") {
			return []parsedWord{w}
		}
		home := w
		home.tilde = true
		return []parsedWord{home, w}
	}
	defer func() {
		if c.sure {
			return
		}
		// Any word can be an operand, a value or an option with its value.
		c.all = nil
		for _, w := range args {
			c.all = append(c.all, w)
			if !startsWithDash(w) {
				continue
			}
			if _, _, eq := strings.Cut(w.text, "="); eq && strings.HasPrefix(w.text, "--") {
				if at := strings.IndexByte(w.text, '='); fixedText(w.parts[:min(at, len(w.parts))]) {
					c.all = append(c.all, attached(w, at+1)...)
				}
				continue
			}
			for k := 1; k < len(w.parts) && k < 10 && w.parts[k-1].Kind == TmplLit && w.parts[k-1].Ch < 0x80; k++ {
				c.all = append(c.all, attached(w, k)...)
			}
		}
	}()
	next := func(opt string, i *int) {
		if *i++; *i < len(args) {
			value(opt, args[*i])
			c.sure = c.sure && !startsWithDash(args[*i])
		}
	}
	for i := 0; i < len(args); i++ {
		w := args[i]
		if !w.dynamic && w.text == "--" {
			c.operands = append(c.operands, args[i+1:]...)
			c.all = append(c.all, args[i+1:]...)
			break
		}
		if !startsWithDash(w) {
			if _, _, fixed := p.fixedPath(w); !fixed && len(w.parts) > 0 && w.parts[0].Kind != TmplLit && !w.tilde {
				p.optionWord = &w
			}
			c.operands = append(c.operands, w)
			c.all = append(c.all, w)
			continue
		}
		name, _, eq := strings.Cut(w.text, "=")
		if strings.HasPrefix(name, "--") {
			c.seen[name] = true
			switch {
			case spec.longNoArg[name] && !eq, spec.longOptArg[name] && !eq:
			case (spec.longReqArg[name] || spec.longOptArg[name]) && eq:
				for _, v := range attached(w, len(name)+1) {
					value(name, v)
				}
			case spec.longReqArg[name]:
				next(name, &i)
			default:
				c.sure = false
			}
			continue
		}
		for j := 1; j < len(w.parts); j++ {
			a := w.parts[j]
			opt := "-" + string(a.Ch)
			if a.Kind == TmplLit && a.Ch < 0x80 && strings.ContainsRune(spec.shortNoArg, a.Ch) {
				c.seen[opt] = true
				continue
			}
			if a.Kind == TmplLit && a.Ch < 0x80 && strings.ContainsRune(spec.shortReqArg+spec.shortOptArg, a.Ch) {
				c.seen[opt] = true
				if j+1 < len(w.parts) {
					for _, v := range attached(w, j+1) {
						value(opt, v)
					}
				} else if strings.ContainsRune(spec.shortReqArg, a.Ch) {
					next(opt, &i)
				}
				break
			}
			c.sure = false
			break
		}
	}
	return c
}

// get returns the values of an option by any of its names.
func (c writerCommand) get(names ...string) (out []parsedWord) {
	for _, n := range names {
		out = append(out, c.values[n]...)
	}
	return out
}

func (c writerCommand) has(names ...string) bool {
	for _, n := range names {
		if c.seen[n] {
			return true
		}
	}
	return false
}

// noteToolWrites records what a command writes through its arguments. curl's
// and wget's options that let the server choose the name are in no table, so
// they ask before this is reached.
func (p *astExtractor) noteToolWrites(prog string, words []parsedWord) {
	args := words[1:]
	if emptyingTools[prog] {
		if prog == "touch" || prog == "truncate" {
			for _, w := range args {
				if !startsWithDash(w) {
					p.noteEmptyProgram(prog, w)
				}
			}
		}
		return
	}
	switch prog {
	case "dd":
		for _, w := range expandBraceWords(args) {
			if strings.HasPrefix(w.text, "of=") {
				p.noteWrite(wordTail(w, 3), writesContent)
			} else if strings.HasPrefix(w.text, "if=") {
				p.noteNamed(wordTail(w, 3))
			} else if p.severalWords(w) || w.dynamic && len(w.parts) > 0 && w.parts[0].Kind == TmplStar {
				p.noteUnknownWrite()
			}
		}
		return
	case "git":
		p.noteGitClone(args)
		return
	case "go", "cargo":
		p.noteInstall(prog, args)
		return
	}
	spec, ok := writerOptions[prog]
	if !ok {
		if spec, ok = transportOptionAllowLists[prog]; !ok || prog == "ssh" {
			return
		}
	}
	if spec.legacyFirst && len(args) > 0 && !startsWithDash(args[0]) {
		args = tarLetters(args, spec)
	}
	c := p.readWriter(args, spec)
	if !c.sure {
		// Every word can be the destination, and the names in it are not known.
		things := []copied{{word: staticWord("files"), tree: true, anyName: true}}
		for _, w := range c.all {
			if name := sourceName(prog, w); name != "" {
				things = append(things, copied{word: w, name: name})
			}
			if target, relative, ok := p.fixedPath(w); ok && relative && target != "" {
				things = append(things, copied{word: w, name: path.Clean(target)}) // cp --parents
			}
		}
		for _, w := range c.all {
			p.noteInto(w, things, false)
		}
		p.noteInto(here(), things[:1], false)
		return
	}
	switch prog {
	case "tee":
		for _, w := range c.operands {
			p.noteWrite(w, writesContent)
		}
	case "patch":
		for _, w := range c.get("-o", "--output", "-r", "--reject-file") {
			p.noteWrite(w, writesContent) // -o is emptied even by --dry-run
		}
		if c.has("--dry-run") {
			return
		}
		for _, w := range c.operands {
			p.noteWrite(w, writesContent)
		}
		for _, w := range c.get("-i", "--input") {
			p.noteNamed(w)
		}
		p.noteUnpack(c.get("-d", "--directory"))
		p.waitFor(nextToChecked, "applies a patch, whose text can name any file, next to %s, which reads settings from files")
	case "curl":
		for _, v := range c.get("-o", "--output") {
			p.noteWrite(curlOutput(v), writesContent)
		}
	case "wget":
		named, dirs := c.get("-O", "--output-document"), c.get("-P", "--directory-prefix")
		for _, v := range named {
			p.noteWrite(v, writesContent)
		}
		if len(named) > 0 || c.has("--spider") {
			return
		}
		var things []copied
		for _, u := range c.operands {
			name := urlFileName(u)
			things = append(things, copied{word: u, name: name, anyName: name == ""})
		}
		if len(dirs) == 0 {
			dirs = append(dirs, here())
		}
		for _, d := range dirs {
			p.noteInto(d, things, true)
		}
	case "tar":
		creates, unpacks := c.has("-c", "--create"), c.has("-x", "--extract")
		if creates {
			for _, v := range c.get("-f", "--file") {
				p.noteWrite(v, writesContent)
			}
		}
		if unpacks { // the members of -c are only read
			for _, w := range c.all {
				p.noteNamed(w)
			}
			p.noteUnpack(c.get("-C", "--directory"))
		}
	case "unzip":
		if !c.has("-l", "-t", "-v", "-p") {
			for _, w := range c.operands {
				p.noteNamed(w)
			}
			p.noteUnpack(c.get("-d"))
		}
	default:
		p.noteCopy(prog, c)
	}
}

// tarLetters writes `tar xfC a dir` as `tar -x -f a -C dir`.
func tarLetters(args []parsedWord, spec optionAllowSpec) []parsedWord {
	var out []parsedWord
	next := 1
	for _, r := range args[0].text {
		out = append(out, staticWord("-"+string(r)))
		if strings.ContainsRune(spec.shortReqArg, r) && next < len(args) {
			out = append(out, args[next])
			next++
		}
	}
	return append(out, args[next:]...)
}

// curlOutput reads `#1` in the name of an output file as a part of the URL.
func curlOutput(w parsedWord) parsedWord {
	for i := 0; i+1 < len(w.parts); i++ {
		a, b := w.parts[i], w.parts[i+1]
		if a.Kind == TmplLit && a.Ch == '#' && b.Kind == TmplLit && (b.Ch >= '0' && b.Ch <= '9' || b.Ch == '{') {
			w.parts = append(append([]TmplAtom(nil), w.parts[:i]...), TmplAtom{Kind: TmplStar})
			w.dynamic = true
			return w
		}
	}
	return w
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
		target, relative, ok := p.fixedPath(b)
		if !ok {
			continue
		}
		p.inLoop(relative, func() {
			dirs := []string{""}
			if relative {
				dirs = p.dirs.known
			}
			for _, d := range dirs {
				if full := path.Join(d, target); p.isProgramPlace(full) {
					p.waitFor(with, fmt.Sprintf("empties %s in a folder the shell looks for programs in, next to %%s; an empty program does nothing and reports success", escapePercent(echoWord(b, "a file"))))
				}
			}
		})
	}
}

// noteUnpack records files with names from an archive or patch, put into dirs or
// into the current folder. tar reads a second -C from the folder of the first.
func (p *astExtractor) noteUnpack(dirs []parsedWord) {
	contents := []copied{{word: staticWord("an archive"), tree: true}}
	if len(dirs) == 0 {
		dirs = []parsedWord{here()}
	}
	joined := ""
	for _, d := range dirs {
		p.noteInto(d, contents, true)
		if target, relative, ok := p.fixedPath(d); ok {
			if !relative {
				joined = ""
			}
			if joined = path.Join(joined, target); joined != path.Clean(target) {
				p.noteInto(staticWord(joined), contents, true)
			}
		}
	}
}

// noteCopy is for the tools that put their sources into the last operand or
// into a folder named by an option.
func (p *astExtractor) noteCopy(prog string, c writerCommand) {
	if prog == "install" && c.has("-d", "--directory") {
		return // makes empty folders
	}
	remote := prog == "rsync" || prog == "scp" || prog == "sftp"
	recursive := prog == "mv" || prog == "ln" || c.has("-r", "-R", "--recursive", "-a", "--archive")
	folders := c.get("-t", "--target-directory")
	isFolder := len(folders) > 0
	sources := expandBraceWords(c.operands)
	if !isFolder {
		switch n := len(sources); {
		case n == 0:
			return
		case n == 1:
			if prog != "ln" && prog != "sftp" {
				p.noteNamed(sources[0])
				return
			}
			folders, isFolder = []parsedWord{here()}, true // `ln -s DIR/NAME` makes ./NAME
		default:
			folders, sources = sources[n-1:], sources[:n-1]
			isFolder = n > 2
		}
	}
	for opt, values := range c.values {
		if opt != "-t" && opt != "--target-directory" && prog != "rsync" { // rsync's are patterns of names to leave out
			for _, v := range values {
				p.noteNamed(v)
			}
		}
	}
	exact := c.has("-T", "--no-target-directory")
	suffixes := []string{""}
	for _, s := range c.get("-S", "--suffix") { // the old file moves to NAME+suffix
		if s.dynamic {
			p.noteUnknownWrite()
		}
		suffixes = append(suffixes, s.text)
	}
	var things []copied
	if c.has("-b", "--backup", "-S", "--suffix") {
		// The ending can also come from a variable of the Pod.
		things = append(things, copied{word: staticWord("a backup"), anyName: true})
	}
	split := false
	if !p.guess(len(sources) * len(suffixes)) {
		return
	}
	for _, src := range sources {
		if remote && isRemotePath(src) {
			// Another machine's file: only its name counts.
		} else {
			if prog == "mv" || prog == "ln" {
				p.noteWrite(src, reaches) // moved away, or reachable by another name
			}
			p.noteNamed(src)
		}
		split = split || src.unquoted || src.hasMultiWordParam
		thing := copied{word: src, name: sourceName(prog, src), tree: recursive}
		thing.anyName = thing.name == "" && remote && strings.Contains(src.text, "://")
		if exact || prog == "rsync" && strings.HasSuffix(src.text, "/") {
			thing.name = "" // the contents, not the folder
		}
		for _, s := range suffixes {
			named := thing
			if named.name != "" {
				named.name += s
			}
			things = append(things, named)
		}
		if target, _, ok := p.fixedPath(src); ok && c.has("--parents") {
			things = append(things, copied{word: src, name: strings.TrimPrefix(path.Clean("/"+target), "/"), tree: recursive})
		}
	}
	if split && !p.opaque {
		// An unquoted $X can be several words or none, so the last word may not be the destination.
		p.noteUnknownWrite()
	}
	for _, f := range folders {
		if remote && prog != "sftp" && isRemotePath(f) {
			return
		}
		p.noteInto(f, things, isFolder)
		for _, s := range suffixes[1:] {
			if target, relative, ok := p.fixedPath(f); ok && s != "" {
				p.notePath(target+s, relative, writesContent, f)
			}
		}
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
		if strings.Contains(w.text, "://") && !plainFileName.MatchString(name) {
			return "" // scp decodes %2e
		}
	}
	if name == "." || name == ".." || name == "~" {
		return ""
	}
	return name
}

var plainFileName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// urlFileName returns the file name wget makes from a URL, or "" when that is
// not certain: wget decodes %, cuts ;type=, expands wildcards in ftp addresses
// and keeps a query in the name.
func urlFileName(w parsedWord) string {
	if w.dynamic && lastFixedPart(w) == "" {
		return ""
	}
	if rest := w.text[strings.Index(w.text, "://")+1:]; strings.HasSuffix(w.text, "/") || strings.HasPrefix(rest, "//") && !strings.Contains(rest[2:], "/") {
		if strings.HasPrefix(w.text, "http") && !strings.ContainsAny(w.text, "?#;%") {
			return "index.html"
		}
		return ""
	}
	name := lastFixedPart(w)
	if !plainFileName.MatchString(name) || name == "." || name == ".." {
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
			joined, ok := p.joinWords(base, args[i])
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
		name := cloneName(operands[0])
		if bundle := strings.TrimSuffix(name, ".bundle"); bundle != name && bundle != "" {
			p.noteCloned(base, baseOK, staticWord(bundle))
		}
		if name == "" || name == ".bundle" {
			if baseOK {
				p.noteInto(base, []copied{{word: operands[0], tree: true}}, true)
			} else {
				p.noteUnknownWrite()
			}
			return
		}
		dest = staticWord(name)
	}
	p.noteCloned(base, baseOK, dest)
}

// cloneName returns the folder name git derives from the address of a
// repository (git_url_basename), or "" when it is not certain. A trailing
// .bundle stays: git cuts it only when the address is a file.
func cloneName(w parsedWord) string {
	s := w.text
	if w.dynamic {
		if s = lastFixedPart(w); s == ".git" {
			return "" // named by the part in front
		}
	}
	if _, rest, ok := strings.Cut(s, "://"); ok {
		s = rest
	}
	host, _, _ := strings.Cut(s, "/")
	s = s[strings.LastIndexByte(host, '@')+1:]
	s = strings.TrimRight(s, "/ \t\n\v\f\r")
	if len(s) > 5 && strings.HasSuffix(s, "/.git") {
		s = strings.TrimRight(s[:len(s)-5], "/")
	}
	if at := strings.LastIndexByte(s, ':'); at > 0 && !strings.Contains(s, "/") && strings.Trim(s[at+1:], "0123456789") == "" {
		s = s[:at]
	}
	s = s[strings.LastIndexAny(s, "/:")+1:]
	s = strings.TrimSuffix(s, ".git")
	if !plainFileName.MatchString(s) || s == "." || s == ".." {
		return ""
	}
	return s
}

func (p *astExtractor) noteCloned(base parsedWord, baseOK bool, dest parsedWord) {
	if p.decidesProgramsText(dest.text) {
		p.failOpaque(controlWriteReason(dest))
		return
	}
	dest, ok := p.joinWords(base, dest)
	if !ok || !baseOK {
		if p.noteWrite(dest, writesContent); !baseOK {
			p.noteUnknownWrite()
		}
		return
	}
	target, relative, _ := p.fixedPath(dest)
	p.notePath(target, relative, reaches, dest)
	p.inLoop(relative, func() {
		if relative && p.dirs.unknown {
			p.noteUnknownWrite()
		}
		dirs := []string{""}
		if relative {
			dirs = p.dirs.known
		}
		for _, d := range dirs {
			full := path.Join(d, target)
			if p.paths().isHome(full) {
				p.failOpaque(controlWriteReason(dest))
				return
			}
			p.noteCopied(full, copied{word: dest, name: "", tree: true}, false)
		}
	})
}

// joinWords returns dir/w as one fixed path.
func (p *astExtractor) joinWords(dir, w parsedWord) (parsedWord, bool) {
	d, _, ok1 := p.fixedPath(dir)
	t, relative, ok2 := p.fixedPath(w)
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
		root, relative, ok := p.fixedPath(w)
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
