package bashgate

import (
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// ---------------------------------------------------------------------------
// Settings that the owner moved with a variable of the Env
//
// A script that sets one of these variables asks (isExecEnvVar). Where the owner set
// it, for the Pod or the bot, the file it names decides what later commands run, so a
// redirection to it asks. docs/design.md names every variable (TestOwnerSettings).
// ---------------------------------------------------------------------------

// ownerSettingKind says what the value of a variable is.
type ownerSettingKind uint8

const (
	envFile       ownerSettingKind = iota // a file
	envFiles                              // files, with : between them
	envFolder                             // a folder with nothing but settings and programs
	envConfigHome                         // what stands for ~/.config
	envModules                            // folders of Python modules, with : between them
	envCommand                            // a command, options or a list: every path in it is a file
)

var ownerSettingLists = []struct {
	kind  ownerSettingKind
	names string
}{
	{envFile, "BASH_ENV ENV PYTHONSTARTUP " + // read by every bash -c, sh -i and python3 -i
		"PIP_CONFIG_FILE UV_CONFIG_FILE NPM_CONFIG_USERCONFIG NPM_CONFIG_GLOBALCONFIG GOENV " +
		"GIT_CONFIG_GLOBAL GIT_CONFIG_SYSTEM WGETRC SYSTEM_WGETRC RIPGREP_CONFIG_PATH LESSKEY LESSKEYIN LESSKEY_SYSTEM LESSKEYIN_SYSTEM " +
		"TF_CLI_CONFIG_FILE TERRAFORM_CONFIG OPENSSL_CONF MISE_GLOBAL_CONFIG_FILE MISE_SYSTEM_CONFIG_FILE MISE_ENV_FILE MISE_DEFAULT_CONFIG_FILENAME MISE_DEFAULT_TOOL_VERSIONS_FILENAME"},
	{envFiles, "KUBECONFIG MISE_OVERRIDE_CONFIG_FILENAMES MISE_OVERRIDE_TOOL_VERSIONS_FILENAMES"},
	{envFolder, "DOCKER_CONFIG CARGO_HOME RUSTUP_HOME GH_CONFIG_DIR COMPOSER_HOME POETRY_CONFIG_DIR DIRENV_CONFIG GNUPGHOME GIT_EXEC_PATH GIT_TEMPLATE_DIR"},
	{envConfigHome, "XDG_CONFIG_HOME"},
	{envModules, "PYTHONPATH"},
	{envCommand, "GIT_SSH GIT_SSH_COMMAND RUSTC_WRAPPER RUSTC_WORKSPACE_WRAPPER NODE_OPTIONS LD_PRELOAD"},
}

var ownerSettings = func() map[string]ownerSettingKind {
	m := map[string]ownerSettingKind{}
	for _, l := range ownerSettingLists {
		for _, name := range strings.Fields(l.names) {
			m[name] = l.kind
		}
	}
	return m
}()

// ownerPlace is one path from such a variable. One that is not absolute counts in every
// folder, because the program can start in any.
type ownerPlace struct {
	kind ownerSettingKind
	path string // clean
}

var folderStart = regexp.MustCompile(`\$(?:PWD|\{PWD\})/+`)

func (g *gatePaths) addOwnerSettings(env podEnvs) {
	home := strings.NewReplacer("${HOME}", g.home, "$HOME", g.home, "${PWD}/", "", "$PWD/", "") // bash expands BASH_ENV
	g.addSSHCommand(env.pod[sshVariable])
	g.addSSHCommand(env.bot[sshVariable])
	for _, vars := range []map[string]string{env.pod, env.bot} {
		for name, value := range vars {
			if up := strings.ToUpper(name); strings.HasPrefix(up, "NPM_CONFIG_") {
				name = up // npm takes any case
			}
			kind, ok := ownerSettings[name]
			if !ok || value == "" {
				continue
			}
			written := value
			value = home.Replace(value)
			// $PWD//a and $PWD/$HOME/a are not below /, as what is left without $PWD/ would be.
			below := func(s string) string { return home.Replace(folderStart.ReplaceAllString(s, "./")) }
			places := []string{value, below(written)}
			switch kind {
			case envFiles, envModules:
				places = append(strings.Split(value, ":"), strings.Split(below(written), ":")...)
			case envCommand:
				places = append(pathsInCommand(value), pathsInCommand(below(written))...)
				if name == "GIT_SSH_COMMAND" {
					// A \$HOME is only one for the command in quotes, so not before they are read.
					for _, p := range append(namesInSSH(written), namesInSSH(value)...) {
						q := home.Replace(p)
						places = append(places, q, below(p))
						if !strings.HasPrefix(q, "/") {
							places = append(places, "./"+q) // -F "~/$HOME/a" and "$PWD/~/a" name a folder ~
						}
						if strings.HasPrefix(p, "~/") || strings.Contains(p, "$") {
							places = append(places, "./"+p) // ssh takes -F '~/a' and '$HOME/a' as they stand
						}
					}
				}
			}
			for _, p := range places {
				if p == "" && kind != envModules {
					continue // Python takes an empty one for the current folder
				}
				if p == "~" || strings.HasPrefix(p, "~/") {
					p = g.home + p[1:]
				}
				spellings := []string{belowAny(p)}
				from := p
				if strings.HasPrefix(path.Clean(p), "../") { // ../../proc/self/cwd/a
					from = "/" + spellings[0]
				}
				if to, _, ok := throughProc(from); ok {
					spellings = append(spellings, belowAny(to))
				}
				for _, p := range spellings {
					spellings = append(spellings, strings.ReplaceAll(p, "%%", "%")) // ssh writes a % so
				}
				for _, p := range spellings {
					if place := (ownerPlace{kind, p}); countsAsPlace(place) && !slices.Contains(g.owner, place) {
						g.owner = append(g.owner, place)
					}
				}
			}
		}
	}
}

// belowAny cleans a path and leaves out every .. at its start: the program can start in
// any folder.
func belowAny(p string) string {
	p = path.Clean(p)
	for strings.HasPrefix(p, "../") {
		p = p[len("../"):]
	}
	return p
}

var quotedPart = regexp.MustCompile(`"[^"]*"|'[^']*'`)

// pathsInCommand returns what can be a path in a value such as "ssh -F ~/c -o A=/b" or
// "--import=file:///a.mjs": the whole, what is in quotes, and every piece with a slash.
func pathsInCommand(value string) []string {
	pieces := strings.FieldsFunc(value, func(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune("\"'`=:;,|&()<>", r) })
	for _, q := range quotedPart.FindAllString(value, -1) {
		pieces = append(pieces, q[1:len(q)-1])
	}
	var paths []string
	for _, p := range append(pieces, value) {
		if strings.HasPrefix(p, "-") { // -F/a/b
			p = p[max(0, strings.IndexAny(p, "/~")):]
		}
		if strings.Contains(p, "/") {
			paths = append(paths, p)
		}
	}
	return paths
}

const (
	// Options of ssh with a value. Any other letter counts as one without, also P, which
	// had none in older versions.
	sshValues = "BbcDEeFIiJLlmOopQRSWw"
	sshFiles  = "FiSEI" // those whose value is a file
	// Settings for -o whose value is a file, next to those with "file" in the name. (ssh
	// takes no Include there.)
	sshFileKeys = "controlpath forwardagent identityagent pkcs11provider revokedhostkeys securitykeyprovider smartcarddevice xauthlocation"
)

var sshSetting = regexp.MustCompile(`(?s)^[\s"']*([A-Za-z0-9]+)["']?\s*=?\s*(.*)$`)

// namesInSSH returns what can be a file in the folder git runs in: `ssh -F cfg`, -Fcfg,
// -vFcfg, -o "ControlPath =cfg". The first word is a program, looked up on PATH, as a
// GIT_SSH=wrap.sh is. (A name in RUSTC_WRAPPER too; one in NODE_OPTIONS is a package, one
// in LD_PRELOAD a library.) The words are read twice, without any quotes (for sh -c '...')
// and as a shell does.
func namesInSSH(value string) []string {
	flat := strings.Fields(strings.NewReplacer(`"`, "", `'`, "").Replace(value))
	names := namesInSSHWords(flat, true)
	names = append(names, namesInSSHCommand(value, sshDepth)...)
	for _, q := range quotedPart.FindAllString(value, -1) {
		q = q[1 : len(q)-1]
		names = append(names, namesInSSHWords([]string{"", q}, false)...)
		for _, join := range []bool{true, false} {
			names = append(names, namesInSSHWords(wordTexts(shellCommands(q, join)), false)...) // sh -c 'ssh -F "my cfg"'
		}
	}
	return names
}

// namesInSSHCommand reads s as a shell does, and what is one word there as a command again:
// sh -c "ssh -F \"cfg\"".
func namesInSSHCommand(s string, depth int) []string {
	words := shellWords(s)
	names := namesInSSHWords(words, false)
	if strings.Contains(s, "\\\n") { // the line goes on; read as two lines too, which only finds more
		split := wordTexts(shellCommands(s, false))
		names = append(names, namesInSSHWords(split, false)...)
		for _, w := range split {
			if !slices.Contains(words, w) {
				words = append(words, w)
			}
		}
	}
	for _, w := range words {
		if depth > 1 && strings.ContainsFunc(w, unicode.IsSpace) {
			names = append(names, namesInSSHCommand(w, depth-1)...)
		}
	}
	return names
}

// namesInSSHWords reads a value of -o up to the next option if the words are flat.
func namesInSSHWords(words []string, flat bool) []string {
	var names []string
	for i, w := range words {
		if at := strings.Index(strings.ToLower(w), "file="); at >= 0 { // IdentityFile=key
			names = append(names, w[at+len("file="):])
		}
		if i == 0 {
			continue
		}
		if !strings.HasPrefix(w, "-") {
			if !strings.Contains(w, "=") && strings.Trim(w, "0123456789") != "" {
				names = append(names, w)
			}
			continue
		}
		at := strings.IndexAny(w, sshValues)
		if at < 0 {
			continue
		}
		val, rest := w[at+1:], words[i+1:]
		if val == "" && len(rest) > 0 {
			val, rest = rest[0], rest[1:]
		}
		switch {
		case strings.Contains(sshFiles, w[at:at+1]):
			names = append(names, val)
		case w[at] == 'o':
			for flat && len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
				val, rest = val+" "+rest[0], rest[1:]
			}
			m := sshSetting.FindStringSubmatch(val)
			if m == nil {
				continue
			}
			if key := strings.ToLower(m[1]); strings.Contains(key, "file") || hasField(sshFileKeys, key) {
				names = append(append(names, m[2]), shellWords(m[2])...)
			}
		}
	}
	return names
}

// shellWord is a word with the names of the variables that a shell puts into it.
type shellWord struct {
	text   string   // with the variables as they stand
	split  []string // without quotes, so that the text can become several words; "?" for $(...) and other forms
	quoted []string // in double quotes
}

// shellWords splits s as a shell does, without expanding anything. An operator ends a word.
func shellWords(s string) []string { return wordTexts(shellCommands(s, true)) }

func wordTexts(commands [][]shellWord) []string {
	var texts []string
	for _, words := range commands {
		for _, w := range words {
			texts = append(texts, w.text)
		}
	}
	return texts
}

// shellCommands is the same with the words of each command for themselves. With join a
// backslash at the end of a line and the end of the line are nothing, as in a shell.
func shellCommands(s string, join bool) [][]shellWord {
	var commands [][]shellWord
	var words []shellWord
	var word shellWord
	var text strings.Builder
	var quote rune
	in, escaped := false, false
	end := func() {
		if in {
			word.text = text.String()
			words = append(words, word)
		}
		text.Reset()
		in, word = false, shellWord{}
	}
	for i, r := range s {
		if (r == '$' || r == '`') && !escaped && quote != '\'' {
			if name := expansion(s[i:]); name != "" && quote == '"' {
				word.quoted = append(word.quoted, name)
			} else if name != "" {
				word.split = append(word.split, name)
			}
		}
		switch {
		case escaped && join && r == '\n':
			escaped = false // the line goes on
		case escaped:
			in = true
			if quote == '"' && !strings.ContainsRune("\"\\$`", r) {
				text.WriteByte('\\')
			}
			text.WriteRune(r)
			escaped = false
		case r == '\\' && quote != '\'':
			escaped = true
		case quote != 0 && r == quote:
			quote = 0
		case quote != 0:
			text.WriteRune(r)
		case r == '"' || r == '\'':
			in, quote = true, r
		case unicode.IsSpace(r) || strings.ContainsRune(";|&<>()", r):
			end()
			if r == '\n' || !unicode.IsSpace(r) {
				commands, words = append(commands, words), nil
			}
		default:
			in = true
			text.WriteRune(r)
		}
	}
	end()
	return append(commands, words)
}

var plainExpansion = regexp.MustCompile(`^\$(?:([A-Za-z_][A-Za-z0-9_]*)|\{([A-Za-z_][A-Za-z0-9_]*)\})`)

// expansion names the variable that s begins with, "?" for any other form that a shell
// replaces, and "" for a $ that stays.
func expansion(s string) string {
	if m := plainExpansion.FindStringSubmatch(s); m != nil {
		return m[1] + m[2]
	}
	if s[0] == '`' || len(s) > 1 && strings.IndexByte("{(@*#?$!-0123456789", s[1]) >= 0 {
		return "?"
	}
	return ""
}

// countsAsPlace leaves out what names no file of its own, such as /dev/null. In
// /dev/shm and /dev/mqueue anybody can make files.
func countsAsPlace(p ownerPlace) bool {
	switch {
	case p.path == "/":
		return false
	case within(p.path, "/dev"):
		return strings.HasPrefix(p.path, "/dev/shm/") || strings.HasPrefix(p.path, "/dev/mqueue/")
	}
	return true
}

// isOwnerSetting reports whether full, which is clean, is such a file.
func (g *gatePaths) isOwnerSetting(full string) bool {
	for _, p := range g.owner {
		switch p.kind {
		case envConfigHome:
			if rest, ok := strings.CutPrefix(full, p.path+"/"); ok && isToolControlPath(".config/"+rest) {
				return true
			}
		case envModules:
			if sameFile(full, p.path) {
				return true // an archive
			}
			if dir, ok := pythonModuleFolder(full); ok && (p.path == "." || sameFile(dir, p.path)) {
				return true
			}
		case envCommand:
			// node adds the ending, and takes index.js for a folder.
			file := full
			if ext := path.Ext(full); hasField(".js .json .node", ext) {
				file = strings.TrimSuffix(full, ext)
			}
			if sameFile(full, p.path) || sameFile(file, p.path) || path.Base(file) == "index" && sameFile(path.Dir(file), p.path) {
				return true
			}
		default:
			if within(full, p.path) || !strings.HasPrefix(p.path, "/") && (sameFile(full, p.path) || strings.Contains("/"+full, "/"+p.path+"/")) {
				return true
			}
		}
	}
	return false
}

// pythonModuleFolder returns the folder of a file that is a module of Python's own, by
// its name: json.py, json.pyc, json/__init__.py.
func pythonModuleFolder(file string) (folder string, ok bool) {
	dir, module := path.Split(file)
	dot := strings.IndexByte(module, '.')
	if dot < 0 || !strings.HasSuffix(module, ".py") && !strings.HasSuffix(module, ".pyc") && !strings.HasSuffix(module, ".so") {
		return "", false
	}
	module = module[:dot]
	if module == "__init__" {
		dir, module = path.Split(path.Clean(dir))
	}
	return path.Clean(dir), pythonModules[module] || strings.HasPrefix(module, "_sysconfigdata_")
}

// sameFile compares a clean path with one that can be relative to any folder.
func sameFile(full, place string) bool {
	return full == place || !strings.HasPrefix(place, "/") && strings.HasSuffix("/"+full, "/"+place)
}

// pythonModules are the modules that come with Python 3.12 to 3.14. A file of that name
// in a folder of PYTHONPATH takes the place of the module in every Python program; any
// other name there is the owner's own code.
// (TestPythonModules compares them with the python3 that is there.)
var pythonModules = envSet(`
	__future__ _abc _aix_support _android_support _apple_support _ast _ast_unparse _asyncio _bisect _blake2 _bootlocale _bootsubprocess _bz2 _codecs
	_codecs_cn _codecs_hk _codecs_iso2022 _codecs_jp _codecs_kr _codecs_tw _collections _collections_abc _colorize _compat_pickle _contextvars _crypt _csv
	_ctypes _curses _curses_panel _datetime _dbm _decimal _elementtree _frozen_importlib _frozen_importlib_external _functools _gdbm _hashlib _heapq _hmac
	_imp _interpchannels _interpqueues _interpreters _io _ios_support _json _locale _lsprof _lzma _markupbase _md5 _msi _multibytecodec _multiprocessing
	_opcode _opcode_metadata _operator _osx_support _overlapped _pickle _posixshmem _posixsubprocess _py_abc _py_warnings _pydatetime _pydecimal _pyio
	_pylong _pyrepl _queue _random _remote_debugging _scproxy _sha1 _sha2 _sha3 _signal _sitebuiltins _socket _sqlite3 _sre _ssl _stat _statistics _string
	_strptime _struct _suggestions _symtable _sysconfig _thread _threading_local _tkinter _tokenize _tracemalloc _types _typing _uuid _warnings _weakref
	_weakrefset _winapi _wmi _xxinterpchannels _xxsubinterpreters _zoneinfo _zstd `, `
	abc aifc annotationlib antigravity argparse array ast asynchat asyncio asyncore atexit audioop base64 bdb binascii bisect builtins bz2 cProfile
	calendar cgi cgitb chunk cmath cmd code codecs codeop collections colorsys compileall compression concurrent configparser contextlib contextvars copy
	copyreg crypt csv ctypes curses dataclasses datetime dbm decimal difflib dis distutils doctest email encodings ensurepip enum errno faulthandler fcntl
	filecmp fileinput fnmatch fractions ftplib functools gc genericpath getopt getpass gettext glob graphlib grp gzip hashlib heapq hmac html http idlelib
	imaplib imghdr imp importlib inspect io ipaddress itertools json keyword lib2to3 linecache locale logging lzma mailbox mailcap marshal math mimetypes
	mmap modulefinder msilib msvcrt multiprocessing netrc nis nntplib nt ntpath nturl2path numbers opcode operator optparse os ossaudiodev pathlib pdb
	pickle pickletools pipes pkgutil platform plistlib poplib posix posixpath pprint profile pstats pty pwd py_compile pyclbr pydoc pydoc_data pyexpat
	queue quopri random re readline reprlib resource rlcompleter runpy sched secrets select selectors shelve shlex shutil signal site smtpd smtplib sndhdr
	socket socketserver spwd sqlite3 sre_compile sre_constants sre_parse ssl stat statistics string stringprep struct subprocess sunau symtable sys
	sysconfig syslog tabnanny tarfile telnetlib tempfile termios textwrap this threading time timeit tkinter token tokenize tomllib trace traceback
	tracemalloc tty turtle turtledemo types typing unicodedata unittest urllib uu uuid venv warnings wave weakref webbrowser winreg winsound wsgiref
	xdrlib xml xmlrpc zipapp zipfile zipimport zlib zoneinfo `)
