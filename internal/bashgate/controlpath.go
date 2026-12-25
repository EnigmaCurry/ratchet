package bashgate

import (
	"github.com/EnigmaCurry/ratchet/internal/bashgate/cardtext"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// ---------------------------------------------------------------------------
// Files that decide what a program runs
//
// git, ssh, curl and the others read settings from files, and several settings
// name a program to run; a file in a PATH folder replaces a program by name. A
// script that writes such a file and then starts the program gets past every
// option table. Two rules stand in the way, both guard rails:
//
//   - Redirections have one fixed path, so the path is judged (noteWrite).
//   - The arguments of cp, tar, curl and the like are NOT read: these programs
//     have too many ways to name a destination. Any command that can write files
//     asks when a program with an option table runs anywhere else in the script
//     (noteProgram). Alone it asks too, but an exact allow rule can cover it
//     (evaluateSimpleCommand).
//
// The other command can stand before or behind, so these wait in pending until
// the whole script is read (settlePending). docs/design.md lists what is not seen.
// ---------------------------------------------------------------------------

const podHome = model.PodHome

// controlNames are files and folders that count wherever they are. A file belongs here
// when another command loads it as a side effect (npm install runs the scripts of
// package.json, every python3 start imports usercustomize). The work itself does not:
// a Makefile, a test, a source file are run by the command that is there to run them.
var controlNames = map[string]bool{
	".git": true, ".gitmodules": true, ".gitattributes": true, ".gitconfig": true,
	".ssh": true, ".curlrc": true, "_curlrc": true, ".wgetrc": true, ".netrc": true, "_netrc": true,
	".docker": true, ".dockercfg": true, // plugins, contexts and credential helpers
	".npmrc": true, ".yarnrc": true, ".yarnrc.yml": true, // script-shell, yarnPath
	".kube": true, ".terraformrc": true, ".terraform.d": true,
	".popt":    true, // rsync: option aliases, which can name programs
	".lesskey": true, ".lessfilter": true, ".sqliterc": true,
	".bash_login": true, ".bash_aliases": true, // the shell; the other start-up files are in isSensitiveControlPath
	// npm, pnpm, yarn, bun and composer: scripts, hooks, script-shell, preload, yarnPath and plugins
	"package.json": true, "package.json5": true, "package.yaml": true, "pnpm-workspace.yaml": true, "npmrc": true, ".yarn": true,
	"bunfig.toml": true, ".bunfig.toml": true, "composer.json": true,
	// pip, uv and poetry: the index packages come from, and the code that builds one
	"pip.conf": true, ".pip": true, "uv.toml": true, "poetry.toml": true,
	"pyproject.toml": true, "setup.cfg": true, "setup.py": true, ".pydistutils.cfg": true,
	// mise and rustup choose the program behind a name, direnv runs the file
	".mise": true, ".miserc.toml": true, ".tool-versions": true, "rust-toolchain": true, "rust-toolchain.toml": true, ".envrc": true, ".direnvrc": true,
	".webpack": true, "binding.gyp": true, // npm install builds from binding.gyp
	".rustup": true, ".composer": true,
	"usercustomize": true, "sitecustomize": true, // every python3 start imports them
}

// pythonFolders are where every python3 start reads the *.pth files, which can hold code.
var pythonFolders = map[string]bool{"site-packages": true, "dist-packages": true}

// isPythonFolder is for one part of a path, which can hold wildcards. A * alone
// could be any folder, so it is none.
func isPythonFolder(c string) bool {
	return pythonFolders[c] || strings.Trim(c, "*") != "" && (MatchGlob(c, "site-packages") || MatchGlob(c, "dist-packages"))
}

// controlNamePrefixes are the starts of names that have several endings, such as
// eslint.config.js, .mjs and .ts.
var controlNamePrefixes = []string{".pnpmfile.", ".eslintrc", "eslint.config.", ".babelrc", "babel.config.", "webpack.config.", ".pnp.", "usercustomize.", "sitecustomize."}

// isControlName is for one part of a path.
func isControlName(c string) bool {
	if controlNames[c] || strings.HasSuffix(c, ".toml") && (strings.HasPrefix(c, "mise.") || strings.HasPrefix(c, ".mise.")) {
		return true
	}
	for _, pre := range controlNamePrefixes {
		if strings.HasPrefix(c, pre) {
			return true
		}
	}
	return false
}

// controlConfigPrefixes are names below a .config folder, by their start.
var controlConfigPrefixes = []string{"git", "gh", "curl", "wget", "rsync", "doctl", "kube", "lesskey", "popt", "sqlite3", "containers", "pnpm"}

// controlConfigNames are whole names there: go would also be the start of others.
var controlConfigNames = map[string]bool{"go": true, "pip": true, "uv": true, "yarn": true, "mise": true, "direnv": true, "pypoetry": true, "composer": true}

// controlEtcPrefixes are system-wide settings of the same programs.
var controlEtcPrefixes = []string{"/etc/gitconfig", "/etc/gitattributes", "/etc/ssh", "/etc/wgetrc", "/etc/curlrc", "/etc/popt", "/etc/rsync", "/etc/kubernetes",
	"/etc/docker", "/usr/libexec/docker", "/usr/lib/docker", "/usr/local/libexec/docker", "/usr/local/lib/docker", "/etc/containers", "/etc/ssl/openssl", "/etc/apt",
	"/etc/mise", "/etc/ld.so"}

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
	home        string
	dirs        []string // on PATH, absolute and clean
	relative    []string // PATH entries that count from the current folder, "." included
	below       []string // PATH folders below a home folder, without it
	settings    []string // folders whose files decide what programs run
	owner       []ownerPlace
	anyFile     bool     // the owner's Env names a file that cannot be told, so every write asks
	sshReads    []string // variables that an owner's GIT_SSH_COMMAND reads
	sshReadsAny bool
	sshReadsOld bool // OLDPWD, which cd sets
	vars        map[string]string
}

var defaultPaths = newGatePaths(model.PodPathsFor(nil, nil))

// podEnvs are the variables the owner gave the Pod and the bot.
type podEnvs struct{ pod, bot map[string]string }

func gatePathsFor(env podEnvs) *gatePaths {
	if len(env.pod) == 0 && len(env.bot) == 0 {
		return defaultPaths
	}
	g := newGatePaths(model.PodPathsFor(env.pod, env.bot))
	g.addOwnerSettings(env)
	return g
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
		for _, h := range []string{m.Home, podHome} {
			if rest, ok := strings.CutPrefix(d, h+"/"); ok && rest != "" {
				g.below = append(g.below, rest)
			}
		}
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
	return g.isOwnerSetting(full)
}

// decidesPrograms is the question asked of every written path.
func (p *astExtractor) decidesPrograms(full string) bool {
	if to, relative, ok := throughProc(full); ok && !relative { // cd /proc; > self/root/a
		full = to
	} else if ok {
		return slices.ContainsFunc(p.dirs.known, func(d string) bool {
			at := path.Join(d, to)
			return p.isSettingsPath(at) || p.isProgramPlace(at)
		})
	}
	return p.isSettingsPath(full) || p.isProgramPlace(full)
}

// decidesProgramsText is the same for a folder that is not fixed text.
func (p *astExtractor) decidesProgramsText(s string) bool {
	return isToolControlPath(s) || isPythonFolder(path.Base(s)) || isSensitiveControlPath(s) || strings.HasPrefix(s, "/") && p.inPathDir(path.Clean(s)) || p.paths().namesHomePathDir(s)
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
		case isControlName(c), strings.HasSuffix(c, ".git") && !last:
			return true
		case c == ".config":
			if last {
				return true
			}
			if next := comps[i+1]; controlConfigNames[next] || strings.ContainsAny(next, "*?[") {
				return true // a wildcard there can find any of them
			}
			for _, pre := range controlConfigPrefixes {
				if strings.HasPrefix(comps[i+1], pre) {
					return true
				}
			}
		case c == "mise" && !last && strings.HasPrefix(comps[i+1], "config"),
			c == ".cargo" && !last && strings.HasPrefix(comps[i+1], "config"),
			c == "gh" && !last && comps[i+1] == "extensions":
			return true
		case isPythonFolder(c) && !last && strings.HasSuffix(p, ".pth"):
			return true
		case c == "hooks" && !last && gitHookNames[comps[i+1]]:
			return true
		case strings.HasPrefix(strings.TrimLeft(c, "*"), ".") && strings.ContainsAny(c, "*?["):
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
	lost    bool     // the same because of leavesLink, which counts for every relative write
	tooMany bool     // more than maxWorkDirs, so any of them may be missing
}

const maxWorkDirs = 64

// add takes a link of the kernel for the folder it leads to, and for the one that is
// written: after cd /proc/self/root a cd .. goes to /proc/self, and with -P to /.
func (d *workDirs) add(p string) {
	to, relative, ok := throughProc(p)
	if ok {
		defer d.addPlace(p)
	}
	switch {
	case !ok:
		d.addPlace(p)
	case !relative:
		d.addPlace(to)
	default:
		for i, k := range slices.Clone(d.known) {
			if i == 0 || !isWritten(k) {
				d.addPlace(path.Join(k, to))
			}
		}
	}
}

// addBelow is for a relative path.
func (d *workDirs) addBelow(p string) {
	for i, k := range slices.Clone(d.known) {
		if i == 0 || !isWritten(k) {
			d.add(path.Join(k, p))
		} else {
			d.addPlace(path.Join(k, p))
		}
	}
}

// isWritten is for a folder in the list that goes through a link of the kernel. All but the
// first, the folder of the call, have what they lead to in the list as well.
func isWritten(p string) bool {
	_, _, ok := throughProc(p)
	return ok
}

func (d *workDirs) addPlace(p string) {
	for _, k := range d.known {
		if k == p {
			return
		}
	}
	if len(d.known) >= maxWorkDirs {
		d.unknown, d.tooMany = true, true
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
		return workDirs{known: []string{path.Clean("/" + strings.TrimLeft(cwd, "/"))}, lost: leavesLink(cwd)}
	case cwd == "~" || strings.HasPrefix(cwd, "~/"):
		return workDirs{known: []string{path.Clean(g.home + cwd[1:])}, unknown: true}
	}
	return workDirs{known: []string{path.Join("/workspace", cwd)}, unknown: true}
}

// fixedPath returns the path of a word whose only unknown part is a leading
// ~, $PWD or a variable such as $HOME that has the same value in the whole Pod.
func (p *astExtractor) fixedPath(w parsedWord) (full string, relative, ok bool) {
	if full, relative, ok = p.writtenPath(w); !ok {
		return "", false, false
	}
	if to, inFolder, ok := throughProc(full); ok && !relative && (inFolder || countsAsPlace(ownerPlace{path: to})) { // > /proc/self/cwd/a
		return to, inFolder, true
	}
	return full, relative, true
}

// writtenPath is the same as it is written, with /proc/self/cwd and every .. in it.
func (p *astExtractor) writtenPath(w parsedWord) (full string, relative, ok bool) {
	base, rest, relative, ok := p.pathStart(w)
	if !ok || !fixedText(rest) {
		return "", false, false
	}
	return base + atomText(rest), relative, true
}

// isLost reports whether a word that is fixed text leaves a link of the kernel with a ..,
// from any folder the script could be in.
func (p *astExtractor) isLost(w parsedWord) bool {
	full, relative, ok := p.writtenPath(w)
	if !ok || !relative {
		return ok && leavesLink(full)
	}
	return slices.ContainsFunc(p.dirs.known, func(d string) bool { return leavesLinkFrom(d, full) })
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

// withStars is the text of a word with a wildcard * for every part that is not fixed.
func withStars(w parsedWord) string {
	var b strings.Builder
	for _, a := range w.parts {
		if a.Kind == TmplLit {
			b.WriteRune(a.Ch)
		} else {
			b.WriteByte('*')
		}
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

// cdTargets returns the words of a cd that can be the folder, and whether there is none:
// not the options -L, -P, -e and -@, also several in one word, and nothing in front of a --.
func cdTargets(words []parsedWord) (targets []parsedWord, none bool) {
	for i, w := range words[1:] {
		if isFixedWord(w) && w.text == "--" {
			targets = append(targets, words[i+2:]...)
			return targets, len(targets) == 0
		}
		if isFixedWord(w) && len(w.text) > 1 && w.text[0] == '-' && strings.Trim(w.text[1:], "LPe@") == "" {
			continue
		}
		targets = append(targets, w)
	}
	return targets, len(targets) == 0
}

// noteCd records a change of folder.
func (p *astExtractor) noteCd(words []parsedWord) {
	if p.loopDepth > 0 {
		p.loopCds = append(p.loopCds, words)
	}
	if len(words) == 1 {
		p.dirs.add(p.paths().home)
		return
	}
	if len(words) == 2 && !words[1].dynamic && words[1].text == "-" {
		return // back to a folder that is in the list already
	}
	targets, noTarget := cdTargets(words)
	if noTarget {
		p.dirs.add(p.paths().home)
	}
	p.dirs.lost = p.dirs.lost || slices.ContainsFunc(targets, p.isLost)
	defer func() { // fixedPath gives only what a link leads to
		for _, w := range targets {
			if full, relative, ok := p.writtenPath(w); ok && !relative && !leavesLink(full) {
				p.dirs.add(path.Clean(full))
			}
		}
	}()
	target, relative, ok := "", false, false
	if len(words) == 2 {
		target, relative, ok = p.fixedPath(words[1])
	}
	if !ok || strings.HasPrefix(target, "-") {
		for _, w := range words[1:] {
			stars := withStars(w)
			for _, text := range []string{w.text, stars} {
				if p.decidesProgramsText(text) {
					p.dirs.add(path.Clean(unknownStart + text))
				}
			}
			places := []string{stars}
			if base, rest, _, ok := p.pathStart(w); ok {
				places = append(places, base+withStars(parsedWord{parts: rest})) // ~/c/m*
			}
			known := slices.Clone(p.dirs.known)
			for _, place := range places {
				starts := []string{""}
				if !strings.HasPrefix(place, "/") {
					starts = known // cd ~/.config && cd "$X"
				}
				for _, d := range starts {
					if full := path.Join(d, place); p.decidesProgramsText(full) || p.paths().isOwnerSetting(full) {
						p.dirs.add(full)
					}
				}
			}
		}
		for _, w := range targets { // cd -P /proc
			if to, relative, ok := p.fixedPath(w); ok && !relative {
				p.dirs.add(path.Clean(to))
			} else if ok {
				p.dirs.addBelow(to)
			}
		}
		p.dirs.unknown = true
		return
	}
	if !relative {
		p.dirs.add(path.Clean(target))
		return
	}
	p.dirs.addBelow(target)
	if p.dirs.unknown && p.decidesProgramsText(target) {
		p.dirs.add(path.Clean(unknownStart + target))
	}
	if p.loopDepth > 0 {
		p.dirs.unknown = true // every pass starts where the last one ended
	}
}

// noteWrite judges the file of an output redirection or of a file tool, which is
// always fixed text (checkWritten). In a loop it is judged once more at the end: the next
// pass starts in the folders the last one went to.
func (p *astExtractor) noteWrite(w parsedWord) {
	target, relative, ok := p.fixedPath(w)
	if !ok {
		p.failOpaque(say("writes to a place that is only known when it runs"))
		return
	}
	file := word(w.text)
	if p.paths().anyFile && (relative || countsAsPlace(ownerPlace{path: path.Clean(target)})) {
		p.failOpaque(say("writes to %s; %s", file, anyFileReason))
		return
	}
	wait := func(n neighbour, reason cardtext.Format) {
		p.waitFor(n, "", func(other cardtext.Text) cardtext.Text { return reason.With(file, other) })
	}
	check := func() {
		if p.isLost(w) {
			p.failOpaque(say("writes to %s, where a .. below /proc or /dev can lead to any folder; write the path out without it", file))
			return
		}
		if relative && p.dirs.lost {
			p.failOpaque(say("writes to %s after a cd with a .. below /proc or /dev, which can lead to any folder; write the whole path", file))
			return
		}
		dirs := []string{""}
		if relative {
			dirs = append([]string{"."}, p.dirs.known...)
		}
		for _, d := range dirs {
			full := path.Join(d, target)
			if p.decidesPrograms(full) {
				p.controlFile = !p.opaque
				p.failOpaque(controlWriteReason(file))
				return
			}
			if belowDescriptor(full) {
				p.failOpaque(say("writes to %s, a file in a folder that is open as a descriptor, and the gate does not know which; write the path of the folder", file))
				return
			}
			if isGitRepoFile(full) {
				wait(nextToGit, cardtext.New("writes to %s, which git can take for its settings, next to %s"))
			}
		}
		if relative && p.dirs.tooMany {
			p.failOpaque(say("writes to %s after changing the folder in too many ways to follow; write the whole path", file))
			return
		}
		if relative && p.dirs.unknown {
			if p.paths().namesHomePathDir(target) {
				p.failOpaque(controlWriteReason(file))
				return
			}
			reason := cardtext.New("writes to %s in a folder that is only known when it runs, next to %s, which reads settings from files; write the path out")
			wait(nextToTabled, reason)
			if !p.isInertName(target) {
				wait(nextToReader, reason)
				p.pending[nextToReader][len(p.pending[nextToReader])-1].own = p.ownTool(target)
			}
		}
	}
	check()
	if relative && p.loopDepth > 0 {
		p.loopWrites = append(p.loopWrites, check)
	}
}

func controlWriteReason(file cardtext.Text) cardtext.Text {
	return say("writes to %s, which can decide what programs like git, npm or the shell run", file)
}

// neighbour is the other command that makes a write matter.
type neighbour uint8

const (
	nextToTabled neighbour = iota // a program with an option table
	nextToGit
	nextToChmod
	nextToReader // a program of settingsReaders
	neighbours
)

// pendingWrite asks when a matching command stands anywhere else in the script,
// or when it is one itself and in a loop.
type pendingWrite struct {
	by     int    // number of the command that writes, 0 for a redirection
	prog   string // its name
	inLoop bool
	own    string // next to this program it does not matter
	reason func(other cardtext.Text) cardtext.Text
}

// seenPrograms remembers enough to answer "is there another one than mine?".
type seenPrograms struct {
	first     int
	firstName string
	otherName string
	names     []string // all of them
}

func (p *astExtractor) waitFor(n neighbour, prog string, reason func(other cardtext.Text) cardtext.Text) {
	w := pendingWrite{prog: prog, inLoop: p.loopDepth > 0, reason: reason}
	if prog != "" {
		w.by = p.commandNumber
	}
	p.pending[n] = append(p.pending[n], w)
}

// fileWriters can put files somewhere. Which options they have does not matter:
// `tar -t`, `patch --dry-run` and `curl` without -o count too. The programs of
// outputOptionTables are not here. Other names are in programAliases.
var fileWriters = func() map[string]bool {
	m := map[string]bool{}
	for _, names := range []string{
		"cp mv ln link install tee dd truncate fallocate patch rename rename.ul prename file-rename savelog gio",
		"curl wget wcurl scp rcp rsync sftp rclone",
		"tar bsdtar cpio bsdcpio pax ar ffmpeg ffprobe unzip bsdunzip zip 7z 7za 7zr 7zz p7zip unrar dpkg dpkg-deb gpgtar",
		"gzip gunzip uncompress gzexe pigz unpigz bzip2 bunzip2 bzexe xz unxz lzma unlzma zstd unzstd zstdmt zstdcat pzstd lz4 lz4c lz4cat unlz4",
		"split csplit ptx cpp objcopy strip elfedit ranlib gcc-ranlib gcov gcov-tool rpcgen gencat hardlink",
		"dpkg-divert dpkg-split dpkg-distaddfile dpkg-genbuildinfo dpkg-genchanges dpkg-gencontrol dpkg-gensymbols dpkg-mergechangelogs dpkg-name dpkg-shlibdeps dpkg-source update-alternatives debconf-copydb ucf ucfr",
		"bzip2recover znew zforce zipcloak zipnote zipsplit streamzip ptargrep pacote",
		"captoinfo infotocap tic iconvconfig ldconfig localedef zic lesskey c_rehash ssh-keygen systemd-creds rtmon update-mime-database",
		"htdbm htdigest htpasswd httxt2dbm split-logfile qt-faststart handlebars babeljs json5 terser helpztags pygettext py3compile py3clean",
		"enc2xs h2ph h2xs libnetcfg pl2pm pod2html pod2man pod2text pod2usage podchecker xsubpp",
		"xkbcomp xkbprint bdftopcf fonttosfnt mkfontdir mkfontscale ucs2any",
	} {
		for _, name := range strings.Fields(names) {
			m[name] = true
		}
	}
	return m
}()

// writesFiles returns how a command can write files, for the text behind "Runs ",
// or "". It also knows the writing subcommands of git, go, cargo and kubectl, and
// the forms in which sort, uniq, shuf and iconv write.
// Nobody reads the options in front of the subcommand of go and cargo, so behind
// one any word counts, and so does any that is not fixed text. (git and
// kubectl ask for those by themselves.)
func writesFiles(prog string, words []parsedWord) cardtext.Text {
	if how := changesSettings(prog, words); how != none {
		return how
	}
	switch prog {
	case "git":
		if at := findCLISubcommandIndex(prog, words); at >= 0 && at < len(words) {
			switch sub := words[at].text; sub {
			case "clone", "init":
				return say("%s, which writes files", progText("git "+sub))
			case "worktree", "submodule":
				return say("%s, which can write files", progText("git "+sub))
			}
		}
	case "go", "cargo":
		options := false
		for _, w := range words[1:] {
			switch {
			case w.text == "install":
				return say("%s install, which writes files", progText(prog))
			case !isFixedWord(w):
				return say("%s with a variable or wildcard (%s) that could be install, which writes files", progText(prog), word(w.text))
			case !strings.HasPrefix(w.text, "-") && !strings.HasPrefix(w.text, "+"):
				if !options {
					return none // another subcommand
				}
			case w.text[0] == '-':
				options = true // the next word can be its value
			}
		}
	case "sort", "uniq", "shuf", "iconv":
		return hasOutputForm(prog, words, outputOptionTables[prog])
	case "kubectl":
		// kubectl goes past empty words and a lone - to its subcommand.
		if at := findCLISubcommandIndex(prog, words); at > 0 && at < len(words) {
			switch words[at].text {
			case "cp":
				return say("kubectl cp, which writes files")
			case "", "-":
				return say("kubectl with an empty word or - in front of its subcommand, which could be cp and write files")
			}
			return kubectlWrites(words[at].text, words[at+1:])
		}
	}
	if fileWriters[prog] {
		return say("%s, which can write files", progText(prog))
	}
	return writesInSomeForm(prog, words)
}

// asksAlone says why a command asks without a neighbour too, unless an exact rule
// covers the whole call: it is a writer, whatever its arguments are, except a curl
// that only prints, or has a form that starts a program.
func asksAlone(prog string, words []parsedWord) cardtext.Text {
	how := changesSettings(prog, words)
	if how != none {
		return how
	}
	if prog == "curl" {
		how = hasOutputForm(prog, words, transportOptionAllowLists[prog])
	} else {
		how = writesFiles(prog, words)
	}
	if how != none {
		return say("%s; the gate does not check where they go", how)
	}
	if how = manyWords(prog, words); how != none {
		return how
	}
	if how = startsInSomeForm(prog, words); how != none {
		return say("%s; %s", how, unchecked)
	}
	return none
}

// curlPrintsTo reports how many words from at on are a curl option that sends the
// output to stdout or to nowhere. Options without a value may stand in front in the
// same word (`-so /dev/null`). Any other name is read as writing.
func curlPrintsTo(words []parsedWord, at int) int {
	nowhere := func(file string) bool { return file == "-" || file == "/dev/null" }
	option := words[at].text
	if option == "--output=/dev/null" {
		return 1
	}
	if option != "--output" {
		letters, file, isOutput := strings.Cut(option, "o")
		if !isOutput || !strings.HasPrefix(letters, "-") || strings.Trim(letters[1:], transportOptionAllowLists["curl"].shortNoArg) != "" {
			return 0
		}
		if file != "" {
			if nowhere(file) {
				return 1
			}
			return 0
		}
	}
	if at+1 < len(words) && isFixedWord(words[at+1]) && nowhere(words[at+1].text) {
		return 2
	}
	return 0
}

// curlFileOptions write a file. All but -o are also missing in curl's option
// table, so that they ask by themselves.
var curlFileOptions = map[string]bool{
	"-o": true, "--output": true, "-O": true, "--remote-name": true, "--remote-name-all": true, "--output-dir": true, "-J": true, "--remote-header-name": true,
	"-D": true, "--dump-header": true, "-c": true, "--cookie-jar": true, "--trace": true, "--trace-ascii": true, "--stderr": true, "--libcurl": true,
	"--etag-save": true, "--hsts": true, "--alt-svc": true, "--ssl-sessions": true, "-K": true, "--config": true,
}

// outputOptionTables has the options that write nothing, for programs that write
// a file only when they are told its name. What is not here counts as writing,
// so -o, and also `sort --compress-program`, which starts a program.
var outputOptionTables = map[string]optionAllowSpec{
	"sort": newOptionSpec(
		optionRule{"-b -d -f -g -i -M -h -n -R -r -V -c -C -m -s -u -z", argNone, "everyday: how to compare, and what to print"},
		optionRule{"--ignore-leading-blanks --dictionary-order --ignore-case --general-numeric-sort --ignore-nonprinting --month-sort --human-numeric-sort --numeric-sort --random-sort --reverse --version-sort --merge --stable --unique --zero-terminated --debug", argNone, "everyday: the long forms"},
		optionRule{"-k --key -t --field-separator -S --buffer-size --parallel --sort", argRequired, "everyday: a value that names no file"},
		optionRule{"--check", argOptional, "read-only: checks the order"},
	),
	"uniq": newOptionSpec(
		optionRule{"-c -d -D -i -u -z --count --repeated --ignore-case --unique --zero-terminated", argNone, "everyday: what to print"},
		optionRule{"-f -s -w --skip-fields --skip-chars --check-chars", argRequired, "everyday: a number"},
		optionRule{"--all-repeated --group", argOptional, "everyday: how to separate groups"},
	),
	"shuf": newOptionSpec(
		optionRule{"-e -r -z --echo --repeat --zero-terminated", argNone, "everyday: what to print"},
		optionRule{"-i -n --input-range --head-count", argRequired, "everyday: numbers"},
	),
	"iconv": newOptionSpec(
		optionRule{"-c -l -s --list --silent --verbose", argNone, "everyday: what to print"},
		optionRule{"-f -t --from-code --to-code", argRequired, "everyday: names an encoding"},
	),
}

// cannotBeOption: every word that w can become starts with a fixed character that
// is not a dash, as in "https://h/$ID" and https://h/x?a=1.
func cannotBeOption(w parsedWord) bool {
	return startsStaticNonDash(w) && !w.hasUnquotedExp && !w.hasMultiWordParam
}

// hasOutputForm returns how a command can write a file, or "", for a program that
// does so only in some forms: with one of curlFileOptions, with an option that is
// not in its table, or as `uniq IN OUT`. Any word that is not fixed text counts;
// for curl only one that could be an option: not one behind a fixed start, nor the
// double-quoted value of an option (-H "Authorization: $TOKEN").
func hasOutputForm(prog string, words []parsedWord, spec optionAllowSpec) cardtext.Text {
	option := func(name string) cardtext.Text {
		if curlFileOptions[name] && prog == "curl" || name == "-o" || name == "--output" {
			return say("%s with %s, which writes files", progText(prog), cardtext.Name(name, curlFileOptions))
		}
		return say("%s with %s, which is not on the gate's list of options that write no files", progText(prog), word(name))
	}
	var writing map[string]bool
	if prog == "curl" {
		writing = curlFileOptions
	}
	operands, isValue, onlyOperands := 0, false, false
	maybeOption := false // the word that needs a value could itself be a value
	for at := 1; at < len(words); at++ {
		w := words[at]
		if prog == "curl" && isFixedWord(w) && w.text == "--" {
			break // everything behind it is an address; the option table has read what is in front
		}
		if prog == "curl" && !isFixedWord(w) && (cannotBeOption(w) || isValue && !maybeOption && isSafeSingleWordValue(w)) {
			isValue = false
			continue
		}
		if !isFixedWord(w) {
			return say("%s with a variable or wildcard (%s) that could make it write files", progText(prog), word(w.text))
		}
		if prog == "curl" {
			if n := curlPrintsTo(words, at); n > 0 {
				at += n - 1
				continue
			}
		}
		wasValue := isValue
		isValue, maybeOption = false, wasValue
		if !wasValue && (onlyOperands || !strings.HasPrefix(w.text, "-") || w.text == "-") {
			operands++
		}
		// A word behind `--`, or one that is a value, is still read as an option too.
		switch {
		case !strings.HasPrefix(w.text, "-") || w.text == "-":
		case w.text == "--":
			onlyOperands = true
		case strings.HasPrefix(w.text, "--"):
			name, _, joined := strings.Cut(w.text, "=")
			if writing[name] || !spec.longNoArg[name] && !spec.longReqArg[name] && !spec.longOptArg[name] {
				return option(name)
			}
			isValue = spec.longReqArg[name] && !joined
		default:
			letters := w.text[1:]
			for i, c := range letters {
				needsValue := strings.ContainsRune(spec.shortReqArg, c)
				if writing["-"+string(c)] || !needsValue && !strings.ContainsRune(spec.shortNoArg, c) {
					return option("-" + string(c))
				}
				if needsValue {
					isValue = i == len(letters)-1 // otherwise the rest is its value
					break
				}
			}
		}
	}
	if prog == "uniq" && operands > 1 {
		return say("uniq with two file names, which writes files")
	}
	return none
}

// noteProgram numbers a command and records what it is next to.
func (p *astExtractor) noteProgram(prog string, words []parsedWord) {
	p.commandNumber++
	see := func(n neighbour) {
		s := &p.seen[n]
		s.names = append(s.names, prog)
		switch {
		case s.first == 0:
			s.first, s.firstName = p.commandNumber, prog
		case s.otherName == "":
			s.otherName = prog
		}
	}
	if hasOptionTable(prog) {
		see(nextToTabled)
	} else if isSettingsReader(prog) {
		see(nextToReader)
	}
	switch prog {
	case "git":
		see(nextToGit)
	case "chmod":
		see(nextToChmod)
	case "touch":
		p.waitFor(nextToChmod, prog, func(other cardtext.Text) cardtext.Text {
			return say("makes an empty file and runs %s; in a folder the shell looks for programs in, an empty program does nothing and reports success", other)
		})
	}
	if p.paths().anyFile {
		how := writesFiles(prog, words)
		switch prog {
		case "curl":
			how = hasOutputForm(prog, words, transportOptionAllowLists[prog])
		case "touch":
			how = say("touch, which makes files")
		}
		if how != none {
			p.failOpaque(say("runs %s; %s", how, anyFileReason))
			return
		}
	}
	if how := writesFiles(prog, words); how != none {
		p.waitFor(nextToTabled, prog, func(other cardtext.Text) cardtext.Text {
			return say("runs %s, in the same command as %s; a file written first could change what that program runs", how, other)
		})
	}
}

func (p *astExtractor) settlePending() {
	for n := range p.pending {
		seen := p.seen[n]
		if seen.first == 0 {
			continue
		}
		for _, w := range p.pending[n] {
			other := seen.firstName
			if seen.first == w.by {
				other = seen.otherName
			}
			if w.own != "" {
				at := slices.IndexFunc(seen.names, func(name string) bool { return name != w.own })
				if at < 0 {
					continue
				}
				other = seen.names[at]
			}
			if other == "" {
				if w.inLoop {
					p.failOpaque(say("runs %s, which can write files, in a loop; a file written by one pass could change what %s runs in the next", progText(w.prog), progText(w.prog)))
					return
				}
				continue
			}
			name := progText(other)
			if other == w.prog {
				name = say("another %s", name)
			}
			p.failOpaque(w.reason(name))
			return
		}
	}
}

// settingsReaders have no option table, but load files of controlNames and
// controlConfigNames as a side effect.
const settingsReaders = "mise npm pnpm yarn composer eslint webpack webpack-cli pip uv poetry pdm bundle go cargo rustc rustup direnv gh docker podman sqlite3"

// inertEndings are of files that these programs do not load by themselves: source files
// that are the work itself, output and texts.
const inertEndings = ".go .py .log .txt .csv .md .out .err .json"

// loadedNames have such an ending but are loaded: from a settings folder (~/.docker,
// ~/.config/composer, ~/.config/containers), or by npm install. What counts in every
// folder, such as package.json, has been asked about before.
const loadedNames = "config.json auth.json daemon.json policy.json meta.json package-lock.json npm-shrinkwrap.json"

// isInertName: in whatever folder it is, no program of settingsReaders loads the file.
func (p *astExtractor) isInertName(target string) bool {
	name := path.Base(target)
	if !hasField(inertEndings, path.Ext(name)) || strings.HasPrefix(name, ".") || hasField(loadedNames, name) {
		return false
	}
	stem := strings.TrimSuffix(name, path.Ext(name))
	_, module := pythonModuleFolder(target)
	for _, place := range p.paths().owner { // what the owner named could be in this folder
		switch base := path.Base(place.path); {
		case name == base, place.kind == envCommand && (stem == base || stem == "index"), place.kind == envModules && module:
			return false
		}
	}
	return true
}

// ownTool names the program that a file is the work itself for: go.mod and go.sum say
// what a Go module is made of, Cargo.toml the same of a crate, so go and cargo are
// started because of them. No other program of settingsReaders loads them, but next to
// one it still asks. go.work and .cargo/config.toml reach other modules: not here.
func (p *astExtractor) ownTool(target string) string {
	name := path.Base(target)
	if slices.ContainsFunc(p.paths().owner, func(place ownerPlace) bool { return path.Base(place.path) == name }) {
		return ""
	}
	switch name {
	case "go.mod", "go.sum":
		return "go"
	case "Cargo.toml":
		return "cargo"
	}
	return ""
}

func isSettingsReader(prog string) bool {
	return hasField(settingsReaders, prog) || hasField(lessPrograms, prog)
}

func hasOptionTable(prog string) bool {
	_, transport := transportOptionAllowLists[prog]
	_, cli := cliGlobalFlagTables[prog]
	return transport || cli
}

func startsWithDash(w parsedWord) bool {
	return len(w.parts) > 0 && w.parts[0].Kind == TmplLit && w.parts[0].Ch == '-' && w.text != "-"
}

func programName(words []parsedWord) string { return filepath.Base(words[0].text) }
