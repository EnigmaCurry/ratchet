package bashgate

import (
	"github.com/EnigmaCurry/ratchet/internal/bashgate/cardtext"
	"strings"
)

// ---------------------------------------------------------------------------
// Option allow-lists for the programs this mode reads option by option.
//
// Scope: git and the transport programs (tar, rsync, ssh, scp, sftp, curl,
// wget) list only
//   - everyday: the forms bots use all day (TestEverydayCommands), and
//   - read-only / output-only: options that select what is read or printed.
//
// Everything else asks. Every entry carries its own one-line reason in `why`;
// an option that needs a longer defence than that does not belong here.
// ---------------------------------------------------------------------------

// optArity says how an option takes its argument. Getting this wrong lets the
// next word hide from the checks, so TestOptionArityMatchesRealBinaries probes
// every entry against the installed program.
type optArity uint8

const (
	argNone     optArity = iota // `--opt`, `-x`: no value, never uses the next word
	argRequired                 // `--opt V`, `--opt=V`, `-x V`, `-xV`: uses the next word when bare
	argOptional                 // `--opt`, `--opt=V`, `-x`, `-xV`: never uses the next word
)

// optionRule allow-lists one option.
type optionRule struct {
	names string // space-separated exact spellings, e.g. "-m --message"
	arity optArity
	why   string // one-line justification (required, see TestEveryAllowedOptionIsJustified)
}

// optionAllowSpec is the lookup form of a list of optionRules plus the
// program's operand rules.
type optionAllowSpec struct {
	rules       []optionRule
	shortNoArg  string
	shortReqArg string
	shortOptArg string
	longNoArg   map[string]bool
	longReqArg  map[string]bool
	longOptArg  map[string]bool

	legacyFirst    bool // tar: argv[1] may be a letter cluster without '-'
	stopAfterPos   int  // ssh: 2 = check up to the remote command, all words static
	allowCountDash bool // git log: -<digits>

	noOperands      bool                                      // operands are not part of any readable form
	operandsNeedOpt []string                                  // operands are readable only after one of these options
	dashDashSafe    bool                                      // `-- WORD` means the same as `WORD`, so card reasons may suggest it
	strictOperands  bool                                      // operands must not start with '-', also after `--`
	repoOperand     bool                                      // git: the first operand names a repository, see repositoryReason
	checkValue      map[string]func(parsedWord) cardtext.Text // options whose value is read too
	fixedStart      string                                    // example of a word with a fixed start, for card reasons
}

func newOptionSpec(rules ...optionRule) optionAllowSpec {
	s := optionAllowSpec{
		rules:      rules,
		longNoArg:  map[string]bool{},
		longReqArg: map[string]bool{},
		longOptArg: map[string]bool{},
		fixedStart: "./$NAME",
	}
	for _, r := range rules {
		for _, n := range strings.Fields(r.names) {
			long := strings.HasPrefix(n, "--") || len(n) > 2
			switch {
			case long && r.arity == argNone:
				s.longNoArg[n] = true
			case long && r.arity == argRequired:
				s.longReqArg[n] = true
			case long:
				s.longOptArg[n] = true
			case r.arity == argNone:
				s.shortNoArg += n[1:]
			case r.arity == argRequired:
				s.shortReqArg += n[1:]
			default:
				s.shortOptArg += n[1:]
			}
		}
	}
	return s
}

func (s optionAllowSpec) with(mod func(*optionAllowSpec)) optionAllowSpec {
	mod(&s)
	return s
}

func dashDashSafe(s *optionAllowSpec) { s.dashDashSafe = true }
func noOperands(s *optionAllowSpec)   { s.noOperands = true }

// strictOperands is for programs that hand their operands on to another program,
// where `--` no longer protects them: git pull drops the `--` and runs
// `git fetch OPERANDS`, and scp, sftp and rsync start ssh with the host name.
func strictOperands(s *optionAllowSpec) { s.strictOperands = true }

// repoOperands is strictOperands for git subcommands whose first operand is a
// repository address or remote name; example is a fixed start for later ones.
func repoOperands(example string) func(*optionAllowSpec) {
	return func(s *optionAllowSpec) {
		s.strictOperands = true
		s.repoOperand = true
		s.fixedStart = example
	}
}

func urlOperands(s *optionAllowSpec) {
	s.dashDashSafe = true
	s.fixedStart = "https://$HOST/path"
}

func revisionOperands(s *optionAllowSpec) { s.fixedStart = "HEAD~$N" }

// transportOptionAllowLists covers archive and transport programs.
var transportOptionAllowLists = map[string]optionAllowSpec{
	"tar": newOptionSpec(
		optionRule{"-c --create", argNone, "everyday: create an archive"},
		optionRule{"-x --extract", argNone, "everyday: unpack an archive"},
		optionRule{"-t --list", argNone, "read-only: list an archive"},
		optionRule{"-v --verbose", argNone, "output-only: print file names"},
		optionRule{"-z --gzip", argNone, "everyday: gzip, a fixed program"},
		optionRule{"-f --file", argRequired, "everyday: names the archive"},
		optionRule{"-C --directory", argRequired, "everyday: names the folder to unpack into"},
		optionRule{"--strip-components", argRequired, "everyday: drops leading folders, takes a number"},
		optionRule{"--version", argNone, "output-only: prints and exits"},
		optionRule{"--help", argNone, "output-only: prints and exits"},
	).with(func(s *optionAllowSpec) { s.legacyFirst = true; s.dashDashSafe = true }),
	"rsync": newOptionSpec(
		optionRule{"-a --archive", argNone, "everyday: copy a tree with its metadata"},
		optionRule{"-v --verbose", argNone, "output-only: print file names"},
		optionRule{"-z --compress", argNone, "everyday: compress on the wire"},
		optionRule{"--exclude", argRequired, "everyday: copies less, value is only a pattern"},
		optionRule{"-n --dry-run", argNone, "read-only: changes nothing"},
		optionRule{"-q --quiet", argNone, "output-only: print less"},
		optionRule{"--progress", argNone, "output-only: print progress"},
		optionRule{"--stats", argNone, "output-only: print totals"},
		optionRule{"--version", argNone, "output-only: prints and exits"},
		optionRule{"--help", argNone, "output-only: prints and exits"},
	).with(strictOperands),
	"ssh": newOptionSpec(
		optionRule{"-p", argRequired, "everyday: port number"},
		optionRule{"-q", argNone, "output-only: print less"},
		optionRule{"-v", argNone, "output-only: print debug messages"},
		optionRule{"-V", argNone, "output-only: prints the version and exits"},
	).with(func(s *optionAllowSpec) { s.stopAfterPos = 2; s.strictOperands = true }),
	"scp": newOptionSpec(
		optionRule{"-r", argNone, "everyday: copy a folder"},
		optionRule{"-q", argNone, "output-only: print less"},
		optionRule{"-v", argNone, "output-only: print debug messages"},
	).with(strictOperands),
	"sftp": newOptionSpec(
		optionRule{"-q", argNone, "output-only: print less"},
		optionRule{"-v", argNone, "output-only: print debug messages"},
	).with(strictOperands),
	"curl": newOptionSpec(
		optionRule{"-s --silent", argNone, "output-only: no progress meter"},
		optionRule{"-S --show-error", argNone, "output-only: print errors with -s"},
		optionRule{"-L --location", argNone, "everyday: follow redirects"},
		optionRule{"-f --fail", argNone, "everyday: fail on an HTTP error"},
		optionRule{"-I --head", argNone, "read-only: fetch headers only"},
		optionRule{"-i --include", argNone, "output-only: print response headers"},
		optionRule{"-v --verbose", argNone, "output-only: print the exchange"},
		optionRule{"-o --output", argRequired, "everyday: names the file to write"},
		optionRule{"-X --request", argRequired, "everyday: HTTP method"},
		optionRule{"-H --header", argRequired, "everyday: request header"},
		optionRule{"-d --data", argRequired, "everyday: request body"},
		optionRule{"-w --write-out", argRequired, "output-only: what to print at the end; see curlWriteOutReason"},
		optionRule{"--version", argNone, "output-only: prints and exits"},
		optionRule{"--help", argNone, "output-only: prints and exits"},
	).with(urlOperands).with(func(s *optionAllowSpec) {
		s.checkValue = map[string]func(parsedWord) cardtext.Text{"-w": curlWriteOutReason, "--write-out": curlWriteOutReason}
	}),
	"wget": newOptionSpec(
		optionRule{"-q --quiet", argNone, "output-only: print less"},
		optionRule{"-c --continue", argNone, "everyday: resume a download"},
		optionRule{"-O --output-document", argRequired, "everyday: names the file to write"},
		optionRule{"-P --directory-prefix", argRequired, "everyday: names the folder to write into"},
		optionRule{"-S --server-response", argNone, "output-only: print response headers"},
		optionRule{"--spider", argNone, "read-only: checks the URL, saves nothing"},
		optionRule{"--version", argNone, "output-only: prints and exits"},
		optionRule{"--help", argNone, "output-only: prints and exits"},
	).with(urlOperands),
}

// gitSubSpec describes one readable git subcommand. Subcommands that take an
// action word (`git stash list`) list each action with its own options, because
// the same letter can change meaning between them (`-m` takes a message for
// `stash push` and nothing for `stash list`).
type gitSubSpec struct {
	bare    *optionAllowSpec           // the form without an action word (nil: asks)
	actions map[string]optionAllowSpec // nil: the subcommand has no action words
}

func plainGit(s optionAllowSpec) gitSubSpec { return gitSubSpec{bare: &s} }

func gitActions(bare *optionAllowSpec, actions map[string]optionAllowSpec) gitSubSpec {
	return gitSubSpec{bare: bare, actions: actions}
}

func specPtr(s optionAllowSpec) *optionAllowSpec { return &s }

// gitSubcommandAllowLists holds every readable git subcommand. A subcommand,
// action or option that is missing here asks. `--help` is left out on purpose:
// it opens a pager, and git reads it as an ordinary value in places
// (`git config NAME VALUE --help` writes the setting).
var gitSubcommandAllowLists = map[string]gitSubSpec{
	"status": plainGit(newOptionSpec(
		optionRule{"-s --short", argNone, "output-only: short format"},
		optionRule{"-b --branch", argNone, "output-only: print the branch"},
		optionRule{"--porcelain", argOptional, "output-only: stable format"},
	).with(dashDashSafe)),
	"diff": plainGit(newOptionSpec(
		optionRule{"--staged --cached", argNone, "read-only: compare the index"},
		optionRule{"--stat", argOptional, "output-only: print a summary"},
		optionRule{"--shortstat", argNone, "output-only: print totals"},
		optionRule{"--numstat", argNone, "output-only: print line counts"},
		optionRule{"--name-only", argNone, "output-only: print file names"},
		optionRule{"--name-status", argNone, "output-only: print file names and states"},
		optionRule{"-U --unified", argOptional, "output-only: context lines"},
		optionRule{"-M", argOptional, "read-only: detect renames"},
		optionRule{"-w", argNone, "read-only: ignore whitespace"},
		optionRule{"--check", argNone, "read-only: report whitespace errors"},
		optionRule{"--no-color", argNone, "output-only: plain text"},
	).with(revisionOperands)),
	"log": plainGit(newOptionSpec(
		optionRule{"--oneline", argNone, "output-only: one line per commit"},
		optionRule{"-n --max-count", argRequired, "read-only: how many commits"},
		optionRule{"--stat", argOptional, "output-only: print a summary"},
		optionRule{"--name-only", argNone, "output-only: print file names"},
		optionRule{"--name-status", argNone, "output-only: print file names and states"},
		optionRule{"-p --patch", argNone, "output-only: print the changes"},
		optionRule{"--graph", argNone, "output-only: draw the history"},
		optionRule{"--decorate", argOptional, "output-only: print branch names"},
		optionRule{"--format --pretty", argOptional, "output-only: print format"},
		optionRule{"--no-color", argNone, "output-only: plain text"},
		optionRule{"--all", argNone, "read-only: every branch"},
		optionRule{"--reverse", argNone, "output-only: oldest first"},
		optionRule{"--no-merges", argNone, "read-only: skip merge commits"},
		optionRule{"--first-parent", argNone, "read-only: main line only"},
		optionRule{"--follow", argNone, "read-only: follow a renamed file"},
		optionRule{"--grep", argRequired, "read-only: search commit messages"},
		optionRule{"--author", argRequired, "read-only: search by author"},
		optionRule{"--since", argRequired, "read-only: start date"},
		optionRule{"--until", argRequired, "read-only: end date"},
		optionRule{"-S", argRequired, "read-only: search changed text"},
	).with(revisionOperands).with(func(s *optionAllowSpec) { s.allowCountDash = true })),
	"show": plainGit(newOptionSpec(
		optionRule{"--stat", argOptional, "output-only: print a summary"},
		optionRule{"--name-only", argNone, "output-only: print file names"},
		optionRule{"--name-status", argNone, "output-only: print file names and states"},
		optionRule{"--oneline", argNone, "output-only: one line per commit"},
		optionRule{"--format --pretty", argOptional, "output-only: print format"},
		optionRule{"-s --no-patch", argNone, "output-only: leave out the changes"},
		optionRule{"--no-color", argNone, "output-only: plain text"},
	).with(revisionOperands)),
	"add": plainGit(newOptionSpec(
		optionRule{"-A --all", argNone, "everyday: stage every change"},
		optionRule{"-n --dry-run", argNone, "read-only: stages nothing"},
		optionRule{"-v --verbose", argNone, "output-only: print file names"},
	).with(dashDashSafe)),
	"commit": plainGit(newOptionSpec(
		optionRule{"-m --message", argRequired, "everyday: commit message"},
		optionRule{"-a --all", argNone, "everyday: include changed tracked files"},
		optionRule{"-q --quiet", argNone, "output-only: print less"},
	).with(dashDashSafe)),
	"push": plainGit(newOptionSpec(
		optionRule{"-u --set-upstream", argNone, "everyday: remember the remote branch"},
		optionRule{"-n --dry-run", argNone, "read-only: sends nothing"},
		optionRule{"-q --quiet", argNone, "output-only: print less"},
		optionRule{"-v --verbose", argNone, "output-only: print more"},
		optionRule{"-f --force", argNone, "named by a starter ask rule, so the owner's rules decide"},
		optionRule{"--force-with-lease", argOptional, "named by a starter ask rule, so the owner's rules decide"},
		optionRule{"--force-if-includes", argNone, "named by a starter ask rule, so the owner's rules decide"},
		optionRule{"-d --delete", argNone, "named by a starter ask rule, so the owner's rules decide"},
		optionRule{"--mirror", argNone, "named by a starter ask rule, so the owner's rules decide"},
		optionRule{"--prune", argNone, "named by a starter ask rule, so the owner's rules decide"},
	).with(repoOperands("refs/heads/$NAME"))),
	"pull": plainGit(newOptionSpec(
		optionRule{"--rebase", argNone, "everyday: replay local commits on top"},
		optionRule{"-q --quiet", argNone, "output-only: print less"},
		optionRule{"-v --verbose", argNone, "output-only: print more"},
	).with(repoOperands("refs/heads/$NAME"))),
	"checkout": plainGit(newOptionSpec(
		optionRule{"-b", argRequired, "everyday: start a new branch, fails if it exists"},
		optionRule{"-q --quiet", argNone, "output-only: print less"},
	).with(func(s *optionAllowSpec) { s.fixedStart = "feature/$NAME" })),
	"restore": plainGit(newOptionSpec( // a starter ask rule decides on the forms that write files
		optionRule{"-S --staged", argNone, "everyday: take files out of the next commit"},
		optionRule{"-W --worktree", argNone, "named by a starter ask rule, so the owner's rules decide"},
		optionRule{"--source", argRequired, "everyday: names the commit to take the files from"},
	).with(dashDashSafe)),
	"switch": plainGit(newOptionSpec(
		optionRule{"-c --create", argRequired, "everyday: start a new branch, fails if it exists"},
		optionRule{"-q --quiet", argNone, "output-only: print less"},
	).with(func(s *optionAllowSpec) { s.fixedStart = "feature/$NAME" })),
	"fetch": plainGit(newOptionSpec(
		optionRule{"--all", argNone, "everyday: every remote"},
		optionRule{"--dry-run", argNone, "read-only: stores nothing"},
		optionRule{"-q --quiet", argNone, "output-only: print less"},
		optionRule{"-v --verbose", argNone, "output-only: print more"},
	).with(repoOperands("refs/heads/$NAME"))),
	"clone": plainGit(newOptionSpec(
		optionRule{"-q --quiet", argNone, "output-only: print less"},
		optionRule{"-v --verbose", argNone, "output-only: print more"},
	).with(repoOperands("./$NAME"))),
	"rev-parse": plainGit(newOptionSpec(
		optionRule{"--short", argOptional, "output-only: short commit id"},
		optionRule{"--abbrev-ref", argOptional, "output-only: branch name"},
		optionRule{"--verify", argNone, "read-only: check one name"},
		optionRule{"--show-toplevel", argNone, "output-only: print the repository folder"},
		optionRule{"--git-dir", argNone, "output-only: print the .git folder"},
		optionRule{"--is-inside-work-tree", argNone, "output-only: print true or false"},
	).with(revisionOperands)),
	"ls-files": plainGit(newOptionSpec(
		optionRule{"-c --cached", argNone, "read-only: tracked files"},
		optionRule{"-m --modified", argNone, "read-only: changed files"},
		optionRule{"-d --deleted", argNone, "read-only: deleted files"},
		optionRule{"-o --others", argNone, "read-only: untracked files"},
		optionRule{"--exclude-standard", argNone, "read-only: skip ignored files"},
	).with(dashDashSafe)),
	"ls-remote": plainGit(newOptionSpec(
		optionRule{"--heads", argNone, "read-only: branches only"},
		optionRule{"--tags", argNone, "read-only: tags only"},
		optionRule{"-q --quiet", argNone, "output-only: print less"},
	).with(repoOperands("refs/heads/$NAME"))),
	"describe": plainGit(newOptionSpec(
		optionRule{"--tags", argNone, "read-only: use any tag"},
		optionRule{"--always", argNone, "output-only: fall back to the commit id"},
		optionRule{"--dirty", argOptional, "output-only: mark local changes"},
		optionRule{"--abbrev", argOptional, "output-only: length of the commit id"},
	).with(revisionOperands)),
	"blame": plainGit(newOptionSpec(
		optionRule{"-L", argRequired, "read-only: line range"},
		optionRule{"-w", argNone, "read-only: ignore whitespace"},
	).with(revisionOperands)),
	"grep": plainGit(newOptionSpec(
		optionRule{"-n --line-number", argNone, "output-only: print line numbers"},
		optionRule{"-i --ignore-case", argNone, "read-only: ignore case"},
		optionRule{"-l --files-with-matches", argNone, "output-only: print file names"},
		optionRule{"-c --count", argNone, "output-only: print counts"},
		optionRule{"-w --word-regexp", argNone, "read-only: whole words"},
		optionRule{"-v --invert-match", argNone, "read-only: lines that do not match"},
		optionRule{"-E --extended-regexp", argNone, "read-only: pattern type"},
		optionRule{"-F --fixed-strings", argNone, "read-only: pattern type"},
		optionRule{"-e", argRequired, "read-only: the pattern"},
	)),
	"branch": plainGit(newOptionSpec(
		optionRule{"-a --all", argNone, "read-only: list every branch"},
		optionRule{"-r --remotes", argNone, "read-only: list remote branches"},
		optionRule{"-v --verbose", argNone, "output-only: print the last commit"},
		optionRule{"-l --list", argNone, "read-only: list by pattern"},
		optionRule{"--show-current", argNone, "output-only: print the current branch"},
		optionRule{"--no-color", argNone, "output-only: plain text"},
	).with(func(s *optionAllowSpec) { s.operandsNeedOpt = []string{"-l", "--list"} })),
	"tag": plainGit(newOptionSpec(
		optionRule{"-l --list", argNone, "read-only: list by pattern"},
		optionRule{"-n", argOptional, "output-only: print message lines"},
		optionRule{"--sort", argRequired, "output-only: order of the list"},
	).with(func(s *optionAllowSpec) { s.operandsNeedOpt = []string{"-l", "--list"} })),
	// config also has to match the exact shape in checkGitConfigShape.
	"config": plainGit(newOptionSpec(
		optionRule{"--get", argNone, "read-only: print one setting"},
		optionRule{"--get-all", argNone, "read-only: print every value of one setting"},
		optionRule{"-l --list", argNone, "read-only: print all settings"},
		optionRule{"--global", argNone, "read-only here: which file to read"},
		optionRule{"--local", argNone, "read-only here: which file to read"},
		optionRule{"--system", argNone, "read-only here: which file to read"},
	)),
	"stash": gitActions(specPtr(newOptionSpec().with(noOperands)), map[string]optionAllowSpec{
		"push": newOptionSpec(
			optionRule{"-m --message", argRequired, "everyday: label for the stash"},
			optionRule{"-q --quiet", argNone, "output-only: print less"},
		).with(dashDashSafe),
		"pop": newOptionSpec(
			optionRule{"-q --quiet", argNone, "output-only: print less"},
		),
		"list": newOptionSpec(
			optionRule{"--oneline", argNone, "output-only: one line per stash"},
		).with(noOperands),
		"show": newOptionSpec(
			optionRule{"-p --patch", argNone, "output-only: print the changes"},
			optionRule{"--stat", argOptional, "output-only: print a summary"},
			optionRule{"--name-only", argNone, "output-only: print file names"},
		).with(func(s *optionAllowSpec) { s.fixedStart = "stash@{$N}" }),
	}),
	"remote": gitActions(specPtr(newOptionSpec(
		optionRule{"-v --verbose", argNone, "output-only: print addresses"},
	).with(noOperands)), map[string]optionAllowSpec{
		"get-url": newOptionSpec(
			optionRule{"--all", argNone, "read-only: every address"},
			optionRule{"--push", argNone, "read-only: the push address"},
		).with(repoOperands("origin")),
		"show": newOptionSpec().with(repoOperands("origin")),
	}),
	"worktree": gitActions(nil, map[string]optionAllowSpec{
		"list": newOptionSpec(
			optionRule{"--porcelain", argNone, "output-only: stable format"},
			optionRule{"-v --verbose", argNone, "output-only: print more"},
		).with(noOperands),
	}),
	// submodule actions run git in other repositories, with their own settings
	// and hooks, so none of them is readable.
	"submodule": gitActions(nil, map[string]optionAllowSpec{}),
}

// cliGlobalFlagTables lists the options accepted BEFORE the subcommand of git,
// kubectl, terraform and doctl. Every such word must also be static. Options
// that load a config file, change the server or carry credentials are left out.
var cliGlobalFlagTables = map[string]optionAllowSpec{
	"git": newGlobalSpec(
		optionRule{"-C", argRequired, "everyday: names the repository folder"},
		optionRule{"-P --no-pager", argNone, "output-only: never starts a pager"},
	),
	"kubectl": newGlobalSpec(
		optionRule{"-n --namespace", argRequired, "everyday: selects a namespace"},
		optionRule{"--context", argRequired, "everyday: selects an entry of the existing config"},
		optionRule{"--cluster", argRequired, "everyday: selects an entry of the existing config"},
	),
	"terraform": newGlobalSpec(
		optionRule{"-chdir", argOptional, "everyday: names the project folder (only as -chdir=DIR)"},
	),
	"doctl": newGlobalSpec(
		optionRule{"--context", argRequired, "everyday: selects an entry of the existing config"},
		optionRule{"-o --output", argRequired, "output-only: text or json"},
	),
}

// newGlobalSpec keeps short options in the exact-spelling sets as well, because
// options before the subcommand are never bundled.
func newGlobalSpec(rules ...optionRule) optionAllowSpec {
	s := newOptionSpec(rules...)
	for _, r := range rules {
		for _, n := range strings.Fields(r.names) {
			switch r.arity {
			case argNone:
				s.longNoArg[n] = true
			case argRequired:
				s.longReqArg[n] = true
			default:
				s.longOptArg[n] = true
			}
		}
	}
	return s
}

// sedSafeOptions lists every option accepted for sed/gsed, with its reason.
var sedSafeOptions = map[string]string{
	"-n": "output-only: print only what the script prints",
	"-E": "read-only: pattern type",
	"-r": "read-only: pattern type",
	"-e": "everyday: the script, which is itself checked",
}

// findReadOnlyNoArgFlags and findReadOnlyArgFlags list every find word starting
// with '-' that is accepted (besides -delete, which the starter rules name).
var findReadOnlyNoArgFlags = map[string]string{
	"-H":                     "read-only: symlink handling",
	"-L":                     "read-only: symlink handling",
	"-P":                     "read-only: symlink handling",
	"-follow":                "read-only: symlink handling",
	"-depth":                 "read-only: visiting order",
	"-d":                     "read-only: visiting order",
	"-daystart":              "read-only: how times are compared",
	"-mount":                 "read-only: stay on one filesystem",
	"-xdev":                  "read-only: stay on one filesystem",
	"-ignore_readdir_race":   "output-only: error messages",
	"-noignore_readdir_race": "output-only: error messages",
	"-empty":                 "read-only: file test",
	"-readable":              "read-only: file test",
	"-writable":              "read-only: file test",
	"-executable":            "read-only: file test",
	"-nouser":                "read-only: file test",
	"-nogroup":               "read-only: file test",
	"-prune":                 "read-only: skip a folder",
	"-print":                 "output-only: print file names",
	"-print0":                "output-only: print file names",
	"-ls":                    "output-only: print file details",
	"-not":                   "read-only: combines tests",
	"-a":                     "read-only: combines tests",
	"-and":                   "read-only: combines tests",
	"-o":                     "read-only: combines tests",
	"-or":                    "read-only: combines tests",
	"-true":                  "read-only: constant test",
	"-false":                 "read-only: constant test",
}

var findReadOnlyArgFlags = map[string]string{
	"-name":       "read-only: name test",
	"-iname":      "read-only: name test",
	"-path":       "read-only: name test",
	"-ipath":      "read-only: name test",
	"-wholename":  "read-only: name test",
	"-iwholename": "read-only: name test",
	"-regex":      "read-only: name test",
	"-iregex":     "read-only: name test",
	"-lname":      "read-only: name test",
	"-ilname":     "read-only: name test",
	"-regextype":  "read-only: pattern type",
	"-type":       "read-only: file test",
	"-xtype":      "read-only: file test",
	"-size":       "read-only: file test",
	"-perm":       "read-only: file test",
	"-user":       "read-only: file test",
	"-group":      "read-only: file test",
	"-uid":        "read-only: file test",
	"-gid":        "read-only: file test",
	"-inum":       "read-only: file test",
	"-links":      "read-only: file test",
	"-samefile":   "read-only: file test",
	"-fstype":     "read-only: file test",
	"-mtime":      "read-only: time test",
	"-mmin":       "read-only: time test",
	"-atime":      "read-only: time test",
	"-amin":       "read-only: time test",
	"-ctime":      "read-only: time test",
	"-cmin":       "read-only: time test",
	"-newer":      "read-only: time test",
	"-anewer":     "read-only: time test",
	"-cnewer":     "read-only: time test",
	"-maxdepth":   "read-only: how deep to look",
	"-mindepth":   "read-only: how deep to look",
	"-printf":     "output-only: print format",
	"-D":          "output-only: debug messages",
}

// ---------------------------------------------------------------------------
// Option checker (one implementation for git and every transport program)
// ---------------------------------------------------------------------------

// isSafeSingleWordValue reports whether bash expands w to exactly one word:
// static text or fully double-quoted expansions.
func isSafeSingleWordValue(w parsedWord) bool {
	return !w.hasUnquotedExp && !w.hasBrace && !w.hasMultiWordParam && !w.hasUnquotedGlob
}

// startsStaticNonDash reports whether the first character of every word w can
// begin with is fixed and is not '-'.
func startsStaticNonDash(w parsedWord) bool {
	return !w.hasBrace && len(w.parts) > 0 && w.parts[0].Kind == TmplLit && w.parts[0].Ch != '-'
}

// isPureGlob reports whether w contains wildcards but nothing else that could
// turn into several words. A match is always a file name, so with a static
// non-dash start (`./*.go`, `dir/*`) it can never read as an option.
func isPureGlob(w parsedWord) bool {
	return w.hasUnquotedGlob && !w.hasUnquotedExp && !w.hasBrace && !w.hasMultiWordParam
}

// isLeadingWildcardGlob reports whether w starts with `*` or `?` (e.g. `*`,
// `*.go`). A leading `[...]` class is left out: `[-]*` is only ever written to
// match names that start with '-'.
func isLeadingWildcardGlob(w parsedWord) bool {
	return isPureGlob(w) && len(w.parts) > 0 && w.parts[0].Kind == TmplStar &&
		(strings.HasPrefix(w.text, "*") || strings.HasPrefix(w.text, "?"))
}

// shortOptionTakingValue returns the value-taking option letter of a dynamic
// word like `-m"$MSG"` or `-am"$MSG"` (0 when w is not of that form).
func shortOptionTakingValue(w parsedWord, spec optionAllowSpec) rune {
	if w.hasBrace || len(w.parts) < 2 || w.parts[0].Kind != TmplLit || w.parts[0].Ch != '-' {
		return 0
	}
	for _, a := range w.parts[1:] {
		if a.Kind != TmplLit {
			return 0
		}
		if strings.ContainsRune(spec.shortNoArg, a.Ch) {
			continue
		}
		if strings.ContainsRune(spec.shortReqArg, a.Ch) || strings.ContainsRune(spec.shortOptArg, a.Ch) {
			return a.Ch
		}
		return 0
	}
	return 0
}

// staticLongOptionName returns `--name` of a dynamic word `--name=...` whose
// name part is static ("" otherwise).
func staticLongOptionName(w parsedWord) string {
	if w.hasBrace || !strings.HasPrefix(w.text, "--") {
		return ""
	}
	for i, a := range w.parts {
		if a.Kind != TmplLit || a.Ch > 0x7e {
			return ""
		}
		if a.Ch == '=' {
			if i < 3 {
				return ""
			}
			return w.text[:i]
		}
	}
	return ""
}

// attachedValueMayBeEmpty reports whether the value glued to a short option
// (`-f"$X"`, opt is the letter found by shortOptionTakingValue) has no fixed
// first character. If it expands to nothing, the program sees a bare `-f` and
// takes the NEXT word, even `--`, as the value.
func attachedValueMayBeEmpty(w parsedWord, opt rune) bool {
	for i, a := range w.parts[1:] {
		if a.Ch == opt {
			return i+2 >= len(w.parts) || w.parts[i+2].Kind != TmplLit
		}
	}
	return true
}

// gitURLSchemes are the address schemes git serves itself. Any other SCHEME://
// and every NAME:: address runs a program called git-remote-NAME (`ext::` runs
// an arbitrary command line, `fd::` uses open file descriptors).
var gitURLSchemes = map[string]bool{
	"http": true, "https": true, "ssh": true, "git": true, "file": true,
	"git+ssh": true, "ssh+git": true,
}

// repositoryReason checks the first operand of a git command that talks to a
// repository. It asks for transport helpers, and for a word whose fixed start
// is too short to rule one out (`"ext$X"`).
func repositoryReason(prog string, w parsedWord) cardtext.Text {
	n := 0
	for n < len(w.parts) && w.parts[n].Kind == TmplLit {
		n++
	}
	lit, complete := make([]rune, n), n == len(w.parts)
	for i := range lit {
		lit[i] = w.parts[i].Ch
	}
	alnum := func(c rune) bool {
		return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
	}
	i := 0
	for i < n && (alnum(lit[i]) || i > 0 && strings.ContainsRune("+-.", lit[i])) {
		i++
	}
	scheme, rest := string(lit[:i]), string(lit[i:])
	unclear := say("%s uses %s, which could name a transport that runs a program; start it with a fixed address, like \"https://$HOST/path\"", progText(prog), word(w.text))
	switch {
	case i == 0 && n > 0:
		return none // `./repo`, `/srv/repo`: a path
	case rest == "":
		if complete {
			return none // a remote name
		}
		return unclear
	case rest[0] != ':':
		return none // `user@host:path`, `dir/repo`
	case strings.HasPrefix(rest, "::"), strings.HasPrefix(rest, "://") && !gitURLSchemes[scheme]:
		return say("%s uses the transport %s, which runs a separate program", progText(prog), word(scheme))
	case !complete && (rest == ":" || rest == ":/"):
		return unclear
	}
	return none
}

func isDashDigits(s string) bool {
	return len(s) > 1 && s[0] == '-' && isPlainUnsignedDecimal(s[1:])
}

// checkOptionAllowList checks args against spec. It returns a card reason when
// the command must ask, and separately the reason to use when a leading
// wildcard operand (`*`, `*.go`) turns out not to stand alone in the script.
//
// Before a literal `--`:
//   - a word that can become several words (unquoted expansion, braces, $@/$*)
//     asks everywhere;
//   - a double-quoted expansion is readable as the value of an allow-listed
//     option, or as an operand that starts with fixed text other than '-';
//   - options must match an exact spelling, and a separate option value must not
//     itself start with '-'. So even a wrong arity in the table cannot hide an
//     option from this check;
//   - a value glued to a short option must have a fixed first character, because
//     an empty one makes the program take the next word instead.
//
// After `--` words are plain operands, except for specs with strictOperands,
// which check them like the operands before it.
func checkOptionAllowList(prog string, args []parsedWord, spec optionAllowSpec) (reason, leadingGlob cardtext.Text) {
	seen := map[string]bool{}
	operand := func(w parsedWord) cardtext.Text {
		if spec.noOperands {
			return say("%s is only readable without further words", progText(prog))
		}
		if len(spec.operandsNeedOpt) > 0 {
			for _, o := range spec.operandsNeedOpt {
				if seen[o] {
					return none
				}
			}
			return say("%s with a name can change the repository; only listing (%s) is readable", progText(prog), word(spec.operandsNeedOpt[len(spec.operandsNeedOpt)-1]))
		}
		return none
	}
	positionals := 0
	// operandWord checks that a word cannot be read as an option.
	operandWord := func(w parsedWord, legacyWord bool) cardtext.Text {
		first := positionals == 0
		positionals++
		sp := spec
		if spec.repoOperand && first {
			sp.fixedStart = "https://$HOST/path"
		}
		switch {
		case !w.dynamic && !w.hasUnquotedGlob:
			if spec.strictOperands && strings.HasPrefix(w.text, "-") {
				return dashOperandReason(prog, w)
			}
		case spec.stopAfterPos > 0:
			return remoteCommandReason(prog, w)
		case !legacyWord && startsStaticNonDash(w) && (isSafeSingleWordValue(w) || isPureGlob(w)):
		case !legacyWord && !spec.repoOperand && isLeadingWildcardGlob(w):
			if leadingGlob == none {
				leadingGlob = leadingGlobReason(prog, w, spec)
			}
		default:
			return dynamicOperandReason(prog, w, sp)
		}
		if spec.repoOperand && first {
			if r := repositoryReason(prog, w); r != none {
				return r
			}
		}
		return operand(w)
	}
	// checked reads the value itself, for the few options where it matters.
	checked := func(opt string, v parsedWord) cardtext.Text {
		if check := spec.checkValue[opt]; check != nil {
			return check(v)
		}
		return none
	}
	// value checks the separate value of option opt at args[i].
	value := func(opt string, i int) cardtext.Text {
		if i >= len(args) {
			return say("%s option %s is missing its argument", progText(prog), word(opt))
		}
		v := args[i]
		if spec.stopAfterPos > 0 && (v.dynamic || v.hasUnquotedGlob) {
			return remoteCommandReason(prog, v)
		}
		if !isSafeSingleWordValue(v) {
			return optionValueReason(prog, v)
		}
		if !v.dynamic && len(v.text) > 1 && v.text[0] == '-' {
			example := opt + "VALUE"
			if strings.HasPrefix(opt, "--") {
				example = opt + "=VALUE"
			}
			return say("%s option %s is followed by a word that starts with '-'; if that word is its value, join them as in %s", progText(prog), word(opt), word(example))
		}
		return checked(opt, v)
	}

	for i := 0; i < len(args); i++ {
		w := args[i]
		if !w.dynamic && !w.hasUnquotedGlob && w.text == "--" {
			if spec.stopAfterPos > 0 && positionals > 0 {
				break // `ssh HOST -- COMMAND`: ssh reads no options after this
			}
			for _, rest := range args[i+1:] {
				if spec.stopAfterPos > 0 && positionals >= spec.stopAfterPos {
					break
				}
				check := operand
				if spec.strictOperands {
					check = func(w parsedWord) cardtext.Text { return operandWord(w, false) }
				}
				if r := check(rest); r != none {
					return r, none
				}
			}
			break
		}

		if w.dynamic || w.hasUnquotedGlob {
			if spec.stopAfterPos > 0 {
				return remoteCommandReason(prog, w), none
			}
			if opt := staticLongOptionName(w); opt != "" {
				if !spec.longReqArg[opt] && !spec.longOptArg[opt] {
					return unlistedOptionReason(prog, opt), none
				}
				if !isSafeSingleWordValue(w) {
					return optionValueReason(prog, w), none
				}
				if r := checked(opt, w); r != none {
					return r, none
				}
				seen[opt] = true
				continue
			}
			if r := shortOptionTakingValue(w, spec); r != 0 {
				if attachedValueMayBeEmpty(w, r) {
					return emptyValueReason(prog, "-"+string(r), strings.ContainsRune(spec.shortReqArg, r)), none
				}
				if !isSafeSingleWordValue(w) {
					return optionValueReason(prog, w), none
				}
				if why := checked("-"+string(r), w); why != none {
					return why, none
				}
				seen["-"+string(r)] = true
				continue
			}
			if r := operandWord(w, spec.legacyFirst && i == 0); r != none {
				return r, none
			}
			continue
		}

		a := w.text
		// tar's first word may be a letter cluster without '-' (`tar czf out.tgz dir`).
		if spec.legacyFirst && i == 0 && !strings.HasPrefix(a, "-") && a != "" {
			values := 0
			for _, r := range a {
				switch {
				case strings.ContainsRune(spec.shortNoArg, r):
				case strings.ContainsRune(spec.shortReqArg, r):
					values++
				default:
					return unlistedOptionReason(prog, a), none
				}
			}
			for ; values > 0; values-- {
				i++
				if r := value(a, i); r != none {
					return r, none
				}
			}
			continue
		}

		if !strings.HasPrefix(a, "-") || a == "-" {
			if r := operandWord(w, false); r != none {
				return r, none
			}
			if spec.stopAfterPos > 0 && positionals >= spec.stopAfterPos {
				break
			}
			continue
		}

		if spec.allowCountDash && isDashDigits(a) {
			continue
		}

		if strings.HasPrefix(a, "--") {
			if eq := strings.IndexByte(a, '='); eq >= 0 {
				if opt := a[:eq]; spec.longReqArg[opt] || spec.longOptArg[opt] {
					if r := checked(opt, staticWord(a[eq+1:])); r != none {
						return r, none
					}
					seen[opt] = true
					continue
				}
				return unlistedOptionReason(prog, a[:eq]), none
			}
			switch {
			case spec.longNoArg[a] || spec.longOptArg[a]:
			case spec.longReqArg[a]:
				i++
				if r := value(a, i); r != none {
					return r, none
				}
			default:
				return unlistedOptionReason(prog, a), none
			}
			seen[a] = true
			continue
		}

		// Short options, possibly bundled: `-x`, `-xyz`, `-xVALUE`.
		letters := []rune(a[1:])
	cluster:
		for li, r := range letters {
			opt := "-" + string(r)
			switch {
			case strings.ContainsRune(spec.shortNoArg, r):
				seen[opt] = true
			case strings.ContainsRune(spec.shortOptArg, r):
				seen[opt] = true
				break cluster // the rest of the word is its value
			case strings.ContainsRune(spec.shortReqArg, r):
				seen[opt] = true
				if li+1 == len(letters) {
					i++
					if reason := value(opt, i); reason != none {
						return reason, none
					}
				} else if reason := checked(opt, staticWord(string(letters[li+1:]))); reason != none {
					return reason, none
				}
				break cluster
			default:
				return unlistedOptionReason(prog, opt), none
			}
		}
	}
	return none, leadingGlob
}

// ---------------------------------------------------------------------------
// Card reasons: say what was found and what to write instead
// ---------------------------------------------------------------------------

// curlWriteOutReason: %output{FILE} in the format of curl -w writes a file, and
// @FILE reads the format from one.
func curlWriteOutReason(v parsedWord) cardtext.Text {
	switch {
	case !isFixedWord(v):
		return say("curl option \"-w\" has a variable or wildcard in its format, which could make it write a file; write the format out")
	case strings.HasPrefix(v.text, "@"):
		return say("curl option \"-w\" reads its format from a file (%s), which could make it write another one; write the format out", word(v.text))
	case strings.Contains(strings.ToLower(v.text), "output{"):
		return say("curl option \"-w\" has a format that writes a file (%s)", word(v.text))
	}
	return none
}

// afterDashesHelps: a word behind -- is no option for prog, and the command does
// not ask in any case for being one that writes files.
func afterDashesHelps(prog string, spec optionAllowSpec) bool {
	return spec.dashDashSafe && (prog == "curl" || !fileWriters[prog])
}

func unlistedOptionReason(prog, opt string) cardtext.Text {
	return say("%s is not on the gate's list for %s", word(opt), progText(prog))
}

func leadingGlobReason(prog string, w parsedWord, spec optionAllowSpec) cardtext.Text {
	if prog == "git checkout" {
		return say("git checkout uses the wildcard %s, which could match a file named like an option, and it throws away changes in the files it matches", word(w.text))
	}
	fix := none
	if afterDashesHelps(prog, spec) {
		fix = say(" or put it after --")
	}
	return say("%s uses the wildcard %s, which could match a file named like an option; write ./ in front of it%s", progText(prog), word(w.text), fix)
}

func dynamicOperandReason(prog string, w parsedWord, spec optionAllowSpec) cardtext.Text {
	afterDashes := none
	if afterDashesHelps(prog, spec) {
		afterDashes = say(" or put it after --")
	}
	switch {
	case w.hasBrace:
		return say("%s uses braces, which can turn into several words; write each word out or put quotes around it", progText(prog))
	case w.hasMultiWordParam:
		return say("%s uses $@ or $*, which can turn into several words; write them out%s", progText(prog), afterDashes)
	case w.hasUnquotedExp:
		if startsStaticNonDash(w) {
			return say("%s has a variable outside of double quotes in %s, so it can turn into several words; put double quotes around it", progText(prog), word(w.text))
		}
		return say("%s has a variable outside of double quotes in %s, so it can turn into several words; write them out%s", progText(prog), word(w.text), afterDashes)
	case w.hasUnquotedGlob:
		return leadingGlobReason(prog, w, spec)
	default:
		return say("%s uses %s, which could begin with '-' and be read as an option; start it with fixed text, like %s%s", progText(prog), word(w.text), word(spec.fixedStart), afterDashes)
	}
}

func emptyValueReason(prog, opt string, separate bool) cardtext.Text {
	fix := say("start the value with fixed text")
	if separate {
		fix = say("write it as a word of its own behind %s, like \"$VALUE\"", word(opt))
	}
	return say("%s has a value glued to %s that could be empty, and then the next word would be taken as the value; %s", progText(prog), word(opt), fix)
}

func dashOperandReason(prog string, w parsedWord) cardtext.Text {
	return say("%s has %s where a host, repository or path belongs; it starts with '-' and can be read as an option even after --; for a file write ./ in front", progText(prog), word(w.text))
}

func optionValueReason(prog string, w parsedWord) cardtext.Text {
	switch {
	case w.hasBrace:
		return say("%s uses braces in an option value; put quotes around the value", progText(prog))
	case w.hasMultiWordParam:
		return say("%s uses $@ or $* in an option value, which can turn into several words; write the value out", progText(prog))
	case w.hasUnquotedExp:
		return say("%s uses a variable without double quotes in an option value; put double quotes around the value", progText(prog))
	default:
		return say("%s uses a wildcard in an option value; put quotes around the value", progText(prog))
	}
}

func remoteCommandReason(prog string, w parsedWord) cardtext.Text {
	what := say("a variable or substitution")
	switch {
	case w.hasBrace:
		what = say("braces")
	case w.hasUnquotedGlob:
		what = say("a wildcard")
	}
	return say("%s uses %s before the remote command; write the host and options out", progText(prog), what)
}

// ---------------------------------------------------------------------------
// git after the subcommand
// ---------------------------------------------------------------------------

// checkGitPostSubcommand checks everything after the git subcommand once
// normalizeCLIGlobalFlags has accepted the words before it. Subcommands outside
// gitSubcommandAllowLists (including user aliases) ask.
func checkGitPostSubcommand(words []parsedWord) (reason, leadingGlob cardtext.Text) {
	subIdx := findCLISubcommandIndex("git", words)
	if subIdx < 0 || subIdx >= len(words) {
		return none, none
	}
	name := "git " + words[subIdx].text
	rest := words[subIdx+1:]
	sub, ok := gitSubcommandAllowLists[words[subIdx].text]
	if !ok {
		return say("git %s is not on the gate's list of git commands", word(words[subIdx].text)), none
	}
	if sub.actions != nil && len(rest) > 0 {
		first := rest[0]
		if first.dynamic || first.hasUnquotedGlob {
			return say("%s uses a variable or wildcard where its action belongs; write the action out", progText(name)), none
		}
		if !strings.HasPrefix(first.text, "-") {
			spec, known := sub.actions[first.text]
			if !known {
				return say("%s %s is not on the gate's list of git commands", progText(name), word(first.text)), none
			}
			return checkOptionAllowList(name+" "+first.text, rest[1:], spec)
		}
	}
	if sub.bare == nil {
		return say("%s is only readable with one of its listed actions right after it", progText(name)), none
	}
	reason, leadingGlob = checkOptionAllowList(name, rest, *sub.bare)
	if reason == none && words[subIdx].text == "config" {
		reason = checkGitConfigShape(rest)
	}
	return reason, leadingGlob
}

// checkGitConfigShape accepts only `git config [--global|--local|--system]
// --get NAME`, the same with --get-all, or with --list/-l and no name. Options
// must come first: git config stops reading options at the first name, so
// `git config NAME --get` WRITES the value "--get".
func checkGitConfigShape(rest []parsedWord) cardtext.Text {
	reads, lists, i := 0, 0, 0
	for ; i < len(rest) && !rest[i].dynamic && strings.HasPrefix(rest[i].text, "-"); i++ {
		switch rest[i].text {
		case "--get", "--get-all":
			reads++
		case "--list", "-l":
			lists++
		case "--global", "--local", "--system":
		default:
			return say("git config is only readable as --get NAME, --get-all NAME, or --list")
		}
	}
	names := len(rest) - i
	if names > 0 && rest[i].hasUnquotedGlob {
		return say("git config uses a wildcard in the setting name; write the name out")
	}
	if (reads == 1 && lists == 0 && names == 1) || (reads == 0 && lists == 1 && names == 0) {
		return none
	}
	return say("git config is only readable as --get NAME, --get-all NAME, or --list, with the options first")
}
