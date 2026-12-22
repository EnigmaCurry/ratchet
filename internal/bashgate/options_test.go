package bashgate

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// ---------------------------------------------------------------------------
// Isolated process runner for every test that starts a real program
// ---------------------------------------------------------------------------

// isolatedCommand prepares a real program so that it cannot prompt, cannot read
// the developer's settings and leaves files only under root (a t.TempDir()):
// new session without a controlling terminal, stdin from /dev/null, a scratch
// HOME and XDG tree, and an environment built from nothing.
func isolatedCommand(t *testing.T, root, dir, bin string, argv ...string) (*exec.Cmd, func()) {
	t.Helper()
	home := filepath.Join(root, "home")
	for _, d := range []string{home, filepath.Join(home, "config"), filepath.Join(home, "cache"),
		filepath.Join(home, "data"), filepath.Join(home, "run"), filepath.Join(home, "tmp")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	cmd := exec.CommandContext(ctx, bin, argv...)
	cmd.Dir = dir
	cmd.Stdin = devNull
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"LC_ALL=C",
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, "config"),
		"XDG_CACHE_HOME=" + filepath.Join(home, "cache"),
		"XDG_DATA_HOME=" + filepath.Join(home, "data"),
		"XDG_RUNTIME_DIR=" + filepath.Join(home, "run"),
		"TMPDIR=" + filepath.Join(home, "tmp"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_PAGER=cat",
		"GIT_EDITOR=true",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid",
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	return cmd, func() {
		cancel()
		devNull.Close()
	}
}

// runIsolated runs bin and returns its combined output; the exit code is ignored.
func runIsolated(t *testing.T, root, dir, bin string, argv ...string) string {
	t.Helper()
	cmd, done := isolatedCommand(t, root, dir, bin, argv...)
	defer done()
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	if err := cmd.Run(); cmd.ProcessState == nil || cmd.ProcessState.ExitCode() == -1 {
		t.Errorf("%s %q did not finish by itself: %v", bin, argv, err)
	}
	return buf.String()
}

// runLiveScript runs a script the way the bash tool does, isolated as above.
func runLiveScript(t *testing.T, dir, script string) string {
	t.Helper()
	return runIsolated(t, t.TempDir(), dir, "bash", "-c", script)
}

// testCommand is isolatedCommand for tests that need the *exec.Cmd itself.
func testCommand(t *testing.T, bin string, argv ...string) *exec.Cmd {
	t.Helper()
	cmd, done := isolatedCommand(t, t.TempDir(), "", bin, argv...)
	t.Cleanup(done)
	return cmd
}

// scratchEnv is the environment isolatedCommand uses, for tests that extend it.
func scratchEnv(t *testing.T) []string {
	t.Helper()
	return testCommand(t, "true").Env
}

// newProbeRepo creates a git repository with one commit, one stash and one
// uncommitted change under root.
func newProbeRepo(t *testing.T, root string) string {
	t.Helper()
	repo := filepath.Join(root, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(body string) {
		if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runIsolated(t, root, repo, "git", "init", "-q", "-b", "main")
	write("one\n")
	runIsolated(t, root, repo, "git", "add", "a.txt")
	runIsolated(t, root, repo, "git", "commit", "-qm", "init")
	runIsolated(t, root, repo, "git", "tag", "v1")
	write("two\n")
	runIsolated(t, root, repo, "git", "stash", "push", "-q")
	write("three\n")
	return repo
}

func evalHuman(t *testing.T, policy model.PodBashApprovalPolicy, cmd string) Decision {
	t.Helper()
	dec, err := NewRuleEngine().Evaluate(context.Background(), EvalRequest{
		Policy: policy, Command: cmd, Tool: model.BashApprovalToolBash, HumanStarted: true,
	})
	if err != nil {
		t.Fatalf("Evaluate(%q): %v", cmd, err)
	}
	return dec
}

func noRulesPolicy() model.PodBashApprovalPolicy {
	return model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules}
}

// ---------------------------------------------------------------------------
// Table walk shared by the tests below
// ---------------------------------------------------------------------------

// optionTable is one allow-list together with how to reach it.
type optionTable struct {
	prog   string   // program
	prefix []string // words between the program and its options
	spec   optionAllowSpec
}

func (o optionTable) name() string { return strings.Join(append([]string{o.prog}, o.prefix...), " ") }

func rulesFromMaps(noArg, withArg map[string]string) []optionRule {
	var out []optionRule
	for n, why := range noArg {
		out = append(out, optionRule{n, argNone, why})
	}
	for n, why := range withArg {
		out = append(out, optionRule{n, argRequired, why})
	}
	return out
}

func allOptionTables() []optionTable {
	var out []optionTable
	for prog, spec := range transportOptionAllowLists {
		out = append(out, optionTable{prog, nil, spec})
	}
	for sub, g := range gitSubcommandAllowLists {
		if g.bare != nil {
			out = append(out, optionTable{"git", []string{sub}, *g.bare})
		}
		for action, spec := range g.actions {
			out = append(out, optionTable{"git", []string{sub, action}, spec})
		}
	}
	for prog, spec := range cliGlobalFlagTables {
		out = append(out, optionTable{prog, []string{"(before the subcommand)"}, spec})
	}
	sedNoArg := map[string]string{}
	for n, why := range sedSafeOptions {
		if n != "-e" {
			sedNoArg[n] = why
		}
	}
	out = append(out,
		optionTable{"sed", nil, optionAllowSpec{rules: rulesFromMaps(sedNoArg, map[string]string{"-e": sedSafeOptions["-e"]})}},
		optionTable{"find", nil, optionAllowSpec{rules: rulesFromMaps(findReadOnlyNoArgFlags, findReadOnlyArgFlags)}},
	)
	sort.Slice(out, func(i, j int) bool { return out[i].name() < out[j].name() })
	return out
}

// writerTables are the tables of writerOptions. A missing option does not ask
// there by itself; it makes every word a possible destination.
func writerTables() []optionTable {
	var out []optionTable
	for prog, spec := range writerOptions {
		out = append(out, optionTable{prog, nil, spec})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].prog < out[j].prog })
	return out
}

// TestEveryAllowedOptionIsJustified enforces the scope rule: each entry states
// in one line why it may run unasked, in one of the accepted categories.
func TestEveryAllowedOptionIsJustified(t *testing.T) {
	ok := regexp.MustCompile(`^(everyday|read-only|output-only|read-only here): \S|^named by a starter ask rule`)
	counts := map[string]int{}
	for _, tab := range append(allOptionTables(), writerTables()...) {
		seen := map[string]bool{}
		for _, r := range tab.spec.rules {
			counts[tab.prog]++
			if !ok.MatchString(r.why) || strings.Contains(r.why, "\n") || len(r.why) > 90 {
				t.Errorf("%s %s: justification %q is missing or not one short line", tab.name(), r.names, r.why)
			}
			for _, n := range strings.Fields(r.names) {
				if seen[n] || !strings.HasPrefix(n, "-") {
					t.Errorf("%s: %q is listed twice or malformed", tab.name(), n)
				}
				seen[n] = true
			}
		}
	}
	t.Logf("justified option entries per program: %v", counts)
}

// ---------------------------------------------------------------------------
// Arity probes against the installed programs
// ---------------------------------------------------------------------------

const probeWord = "--ratchet-bogus-arity-probe"

// arityProbe asks one real program whether an option uses up the next word. It
// places a word the program cannot know after the option: a program that
// complains about the word has not consumed it. No probe names a host or URL,
// so none of them has anything to connect to.
type arityProbe struct {
	prog     string
	word     string         // the unknown word
	rejected *regexp.Regexp // how the program reports it
	argv     func(prefix []string, opt string) []string
}

var arityProbes = func() map[string]arityProbe {
	plain := func(word string) func([]string, string) []string {
		return func(prefix []string, opt string) []string {
			out := append([]string(nil), prefix...)
			if opt != "" {
				out = append(out, opt)
			}
			out = append(out, word)
			if len(prefix) == 1 && prefix[0] == "log" {
				out = append(out, "a.txt") // --follow refuses to start without a path
			}
			return out
		}
	}
	quoted := regexp.QuoteMeta(probeWord)
	longOpt := regexp.MustCompile(`(?i)(unknown|unrecognized|invalid|illegal) (option|argument)[^\n]*` +
		strings.TrimPrefix(quoted, "--") + `|` + quoted + `[^\n]*(unknown option|is unknown)`)
	// git blame reports "(null)" in place of a long name; git diff and git stash
	// show answer an unknown word after some options with their usage text only.
	gitOpt := regexp.MustCompile(longOpt.String() + `|unknown option .\(null\)|(?m)^usage: git (diff|stash show) `)
	sshOpt := regexp.MustCompile(`(?i)(unknown|unrecognized|invalid|illegal) option -- '?@`)
	return map[string]arityProbe{
		"git":   {"git", probeWord, gitOpt, plain(probeWord)},
		"tar":   {"tar", probeWord, longOpt, plain(probeWord)},
		"rsync": {"rsync", probeWord, longOpt, plain(probeWord)},
		"curl":  {"curl", probeWord, longOpt, plain(probeWord)},
		"wget":  {"wget", probeWord, longOpt, plain(probeWord)},
		"sed":   {"sed", probeWord, longOpt, plain(probeWord)},
		// OpenSSH has short options only and names just the letter; "@" is no
		// option in any release.
		"ssh":     {"ssh", "-@", sshOpt, plain("-@")},
		"scp":     {"scp", "-@", sshOpt, plain("-@")},
		"sftp":    {"sftp", "-@", sshOpt, plain("-@")},
		"cp":      {"cp", probeWord, longOpt, plain(probeWord)},
		"mv":      {"mv", probeWord, longOpt, plain(probeWord)},
		"ln":      {"ln", probeWord, longOpt, plain(probeWord)},
		"install": {"install", probeWord, longOpt, plain(probeWord)},
		"tee":     {"tee", probeWord, longOpt, plain(probeWord)},
		"patch":   {"patch", probeWord, longOpt, plain(probeWord)},
		// unzip takes a word it does not use as a value for the archive.
		"unzip": {"unzip", "none.zip", regexp.MustCompile(`cannot find or open none\.zip`), plain("none.zip")},
		"find":  {"find", "-ratchet-bogus", regexp.MustCompile(`unknown predicate .-ratchet-bogus`), plain("-ratchet-bogus")},
	}
}()

// consumesNextWord reports whether the real program used probe.word as opt's value.
func (p arityProbe) consumesNextWord(t *testing.T, root, dir string, prefix []string, opt string) (bool, string) {
	t.Helper()
	if p.prog == "find" && (opt == "-user" || opt == "-group") {
		// A name here is looked up through a local system socket. Give a number
		// instead: only if it is used as the value does find reach the word.
		out := runIsolated(t, root, dir, "find", opt, "0", p.word)
		return p.rejected.MatchString(out), out
	}
	out := runIsolated(t, root, dir, p.prog, p.argv(prefix, opt)...)
	if opt != "" && strings.Contains(out, "invalid argument '"+p.word+"' for '"+opt+"'") {
		return true, out // cp --no-preserve took it and has a list of values
	}
	// Some options (`git log --format`) are refused outright without `=value`.
	refusedItself := opt != "" && strings.Contains(out, "unrecognized argument: "+opt+"\n")
	return !p.rejected.MatchString(out) && !refusedItself, out
}

// probesNotPossible lists options that print and exit, or that pass unknown
// words through, so that the next word is never looked at. All are argNone or
// argOptional, i.e. the gate itself still checks the word after them.
var probesNotPossible = map[string]string{
	"--version": "prints and exits before reading the next word",
	"--help":    "prints and exits before reading the next word",
	"ssh -V":    "prints and exits before reading the next word",
	"unzip -p":  "says nothing about an archive it cannot find",
}

func probeNotPossible(tab optionTable, opt string) bool {
	if probesNotPossible[opt] != "" || probesNotPossible[tab.prog+" "+opt] != "" {
		return true
	}
	// git rev-parse echoes words it does not know instead of rejecting them.
	return tab.name() == "git rev-parse"
}

func TestOptionArityMatchesRealBinaries(t *testing.T) {
	root := t.TempDir()
	repo := newProbeRepo(t, root)
	probed := map[string]int{}
	for _, tab := range append(allOptionTables(), writerTables()...) {
		probe, ok := arityProbes[tab.prog]
		if !ok || (len(tab.prefix) == 1 && strings.HasPrefix(tab.prefix[0], "(")) {
			continue // pre-subcommand tables: see TestGlobalFlagArityMatchesRealGit
		}
		if _, err := exec.LookPath(tab.prog); err != nil {
			t.Logf("%s is not installed, not probed", tab.prog)
			continue
		}
		t.Run(tab.name(), func(t *testing.T) {
			if len(tab.spec.rules) > 0 && tab.name() != "git rev-parse" {
				if used, out := probe.consumesNextWord(t, root, repo, tab.prefix, ""); used {
					t.Fatalf("probe is blind: %s does not report %s: %q", tab.name(), probe.word, out)
				}
			}
			for _, r := range tab.spec.rules {
				for _, opt := range strings.Fields(r.names) {
					if probeNotPossible(tab, opt) {
						if r.arity == argRequired {
							t.Errorf("%s %s takes a value and must be probed", tab.name(), opt)
						}
						continue
					}
					probed[tab.prog]++
					used, out := probe.consumesNextWord(t, root, repo, tab.prefix, opt)
					if used != (r.arity == argRequired) {
						t.Errorf("%s %s: table says it uses the next word: %v, the program: %v (%q)",
							tab.name(), opt, r.arity == argRequired, used, out)
					}
				}
			}
		})
	}
	t.Logf("options probed per program: %v", probed)
}

// TestArityProbeDetectsWrongTables is the probe's own mutation test: for every
// program it flips the arity of an option in both directions and requires the
// probe to notice.
func TestArityProbeDetectsWrongTables(t *testing.T) {
	root := t.TempDir()
	repo := newProbeRepo(t, root)
	for _, tc := range []struct {
		prog        string
		prefix      []string
		takesNone   string // really takes no value; claim that it does
		takesOneArg string // really takes a value; claim that it does not
	}{
		{"git", []string{"diff"}, "--function-context", "--diff-filter"},
		{"git", []string{"stash", "list"}, "-m", "-n"},
		{"git", []string{"stash", "show"}, "-m", "--diff-filter"},
		{"git", []string{"stash", "push"}, "-q", "-m"},
		{"git", []string{"remote", "add"}, "-f", "-t"},
		{"git", []string{"worktree", "list"}, "--porcelain", "--expire"},
		{"git", []string{"branch"}, "-a", "--sort"},
		{"git", []string{"tag"}, "-l", "--sort"},
		{"git", []string{"config"}, "--list", "--file"},
		{"tar", nil, "-z", "-f"},
		{"rsync", nil, "-a", "--exclude"},
		{"curl", nil, "--silent", "--output"},
		{"wget", nil, "--quiet", "--output-document"},
		{"ssh", nil, "-v", "-p"},
		{"scp", nil, "-r", "-P"},
		{"sftp", nil, "-q", "-P"},
		{"sed", nil, "-n", "-e"},
		{"find", nil, "-print", "-name"},
		{"cp", nil, "-r", "--no-preserve"},
		{"mv", nil, "-n", "-S"},
		{"ln", nil, "-s", "-t"},
		{"install", nil, "-D", "-m"},
		{"patch", nil, "-R", "-o"},
		{"unzip", nil, "-q", "-d"},
	} {
		t.Run(strings.Join(append([]string{tc.prog}, tc.prefix...), " "), func(t *testing.T) {
			if _, err := exec.LookPath(tc.prog); err != nil {
				t.Skipf("%s is not installed", tc.prog)
			}
			probe := arityProbes[tc.prog]
			if used, out := probe.consumesNextWord(t, root, repo, tc.prefix, tc.takesNone); used {
				t.Errorf("a table claiming %s takes a value would go unnoticed: %q", tc.takesNone, out)
			}
			if used, out := probe.consumesNextWord(t, root, repo, tc.prefix, tc.takesOneArg); !used {
				t.Errorf("a table claiming %s takes no value would go unnoticed: %q", tc.takesOneArg, out)
			}
		})
	}
}

// TestGlobalFlagArityMatchesRealGit probes git's options before the subcommand.
// kubectl, terraform and doctl are not probed (documented as not verified).
func TestGlobalFlagArityMatchesRealGit(t *testing.T) {
	root := t.TempDir()
	repo := newProbeRepo(t, root)
	unknown := regexp.MustCompile(`unknown option: ` + probeWord)
	for _, r := range cliGlobalFlagTables["git"].rules {
		for _, opt := range strings.Fields(r.names) {
			out := runIsolated(t, root, repo, "git", opt, probeWord, "status")
			if used := !unknown.MatchString(out); used != (r.arity == argRequired) {
				t.Errorf("git %s uses the next word: %v, table says %v (%q)", opt, used, r.arity == argRequired, out)
			}
		}
	}
}

// TestGateNeverSkipsAnOptionLikeWord is the in-process half: whatever the table
// says, an unknown option after any allow-listed option asks. For options that
// take a value this is the defence against a wrong table entry.
func TestGateNeverSkipsAnOptionLikeWord(t *testing.T) {
	for _, tab := range allOptionTables() {
		for _, r := range tab.spec.rules {
			for _, opt := range strings.Fields(r.names) {
				var cmd string
				switch {
				case tab.prog == "find":
					if r.arity == argRequired {
						continue // `find -name -foo` is a legal test on a name; arity is probed
					}
					cmd = "find . " + opt + " " + probeWord
				case len(tab.prefix) == 1 && strings.HasPrefix(tab.prefix[0], "("):
					cmd = tab.prog + " " + opt + " " + probeWord + " status"
				default:
					cmd = tab.name() + " " + opt + " " + probeWord
				}
				if dec := evalHuman(t, noRulesPolicy(), cmd); dec.Action != ActionAsk || !dec.Opaque {
					t.Errorf("%q ran without asking (%s)", cmd, dec.Reason)
				}
			}
		}
	}
}
