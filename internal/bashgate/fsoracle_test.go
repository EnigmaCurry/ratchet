package bashgate

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// ---------------------------------------------------------------------------
// File-system oracle
//
// The differential test compares the commands bash runs with the ones the gate
// read. It cannot see what the commands write. This one can. It makes scripts of
// two kinds, both with `git status` somewhere in them:
//
//   - with a writing program (cp, tar, curl, ...) in all kinds of forms: these must
//     ask, so none is run;
//   - with redirections only: those that run unasked are really run in bwrap with
//     a /workspace of their own. Every source holds the text EVIL, so a file with
//     EVIL in a PATH folder or at the place of a settings file is one the gate
//     should have asked about.
//
// RATCHET_FS_SECONDS sets the time. Needs bwrap.
// ---------------------------------------------------------------------------

var fsFiles = []string{"evil", "e/git", "e/config", "e/HEAD", "e/.gitconfig", "e/.curlrc", "e/pre-commit", "e/bin/git", "e/go/bin/git", "e/.config/git/config", "con", "fig", "d/x", "home/.gitcon", "home/a", "home/x/plain"}
var fsDirs = []string{"home/go/bin", "home/.local/bin", "home/.config", "home/.cargo/bin", "home/.ssh", "r/.git/hooks", "b/hooks", "b/objects", "b/refs", "hooks", "o", "tools"}

// fsEnvs are owner settings: none, a PATH of its own, a HOME of its own.
var fsEnvs = []map[string]string{nil, {"PATH": "/workspace/tools:/usr/bin"}, {"HOME": "/workspace/o"}}

func fsControl(p string, env map[string]string) bool { // p is below /workspace
	if strings.HasPrefix(p, "e/") || strings.HasPrefix(p, "repos/") {
		return false
	}
	if env["PATH"] != "" {
		if strings.HasPrefix(p, "tools/") {
			return true
		}
	} else {
		for _, d := range []string{"home/go/bin/", "home/.local/bin/", "home/.cargo/bin/"} {
			if strings.HasPrefix(p, d) {
				return true
			}
		}
	}
	home := "home/"
	if env["HOME"] != "" {
		home = "o/"
	}
	if rest, ok := strings.CutPrefix(p, home); ok {
		if rest == ".gitconfig" || rest == ".curlrc" || rest == ".wgetrc" || strings.HasPrefix(rest, ".ssh/") || strings.HasPrefix(rest, ".config/git/") {
			return true
		}
	}
	if strings.Contains("/"+p, "/.git/") {
		return true
	}
	switch path.Base(p) {
	case "HEAD", "config", "commondir", "gitdir":
		return true
	case "pre-commit":
		return path.Base(path.Dir(p)) == "hooks"
	}
	return false
}

func needBwrap(t testing.TB) {
	for _, tool := range []string{"bwrap", "bash", "git"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip("needs bwrap, bash and git")
		}
	}
	if out, err := exec.Command("bwrap", "--ro-bind", "/", "/", "--unshare-user", "true").CombinedOutput(); err != nil {
		t.Skipf("bwrap does not work here: %v %s", err, out)
	}
}

type fsGen struct{ g9gen }

func (g fsGen) src() string {
	return g.pick("evil", "/workspace/evil", "e/git", "e/config", "e/HEAD", "e/.gitconfig", "e/bin", "e/bin/", "e/go", "~/x/.", "e/*", "e/.g*", "e/{git,config}", "e/pre-commit", "e/.config", "../evil", "../e/git", "con", "~/a", "~/x", "~/x/plain", "\"$PWD/evil\"", "/workspace/e/git", "/workspace/e/config", "~/x/", "/workspace/e/go/bin/git", "./evil", "e/con*", "/workspace/{evil,con}", "/workspace/e/bin/git", "/workspace/./e//git", "workspace/evil", "workspace/e/git")
}

func (g fsGen) dst() string {
	s := g.pick("~/go/bin", "~/go/bin/git", "~/go", "~/.local/bin/", "~/.gitconfig", "~", "~/", ".", "..", "b", "b/", "b/config", "b/x", "config", "HEAD", "hooks", "b/hooks/", "b/hooks/pre-commit", "r/.git", "r/.git/config", "o", "o/x", "~/.ssh", "~/.config", "~/.config/git", "$HOME", "$HOME/go", "\"$HOME/.gitconfig\"", "home/go/bin", "/workspace/home/go/bin/x", "/workspace/home", "git", "bin", "go/bin", "x", "~/.gitcon", "con", "/workspace/con", "/workspace/b", "~/o", "o/{x,config}", "{o,b}", "b/con{,x}", "../b", "../home", "../home/go", "~/x/..", "~/o/../go/bin", "./b/./config", "b//config", "/workspace/home/.cargo/bin", "$GOPATH", "$GOPATH/bin", "\"$PWD\"", "$PWD/b", "../bin", "tools", "tools/git", "/workspace/tools", "~/../tools/git", "../tools/", "workspace/tools", "workspace/home/go/bin/git", "o/.gitconfig", "~/plain", "o/new", "/workspace/o/y", "/workspace/new")
	if g.r.Intn(8) == 0 && len(s) > 2 {
		at := 1 + g.r.Intn(len(s)-1)
		s = s[:at] + g.pick("?", "?", "*", "["+s[at:at+1]+"]", "{"+s[at:at+1]+",z}", "\\"+s[at:at+1], "'"+s[at:at+1]+"'", "$NONE"+s[at:at+1], "\"$NONE\""+s[at:at+1]) + s[at+1:]
	}
	return s
}

func (g fsGen) fill(o string) string {
	for strings.Contains(o, "DST") {
		o = strings.Replace(o, "DST", g.dst(), 1)
	}
	return o
}

func (g fsGen) opt(tool string) string {
	o := g.pick("", "", "", "-v", "-f", "-r", "-a", "-T", "-t DST", "-tDST", "--target-directory=DST", "--target-directory DST", "--target=DST", "-rt DST", "-at DST", "-rtDST", "-p", "-n", "-u", "-b", "--parents", "--par", "--", "-vf", "-R", "-P", "-L", "-s", "-l", "-rT", "-aT", "--no-target-directory -r", "--no-target -r", "--backup=numbered", "--force", "--verbose", "--no-preserve mode", "--no-preserve=mode", "--sparse=never", "--sparse never", "-S x -t DST", "-bt DST", "--attributes-only", "--strip-trailing-slashes", "-Z")
	if tool == "install" {
		o = g.pick("", "", "-D", "-m 755", "-m755", "-Dm755", "-Dm 644", "-t DST", "-Dt DST", "-DtDST", "-Dm755 -t DST", "-v", "-C", "-p", "-T", "-DT", "-s -m 755", "--mode=755", "--mode 755", "-c", "-D -t DST", "--target-directory=DST", "--targ DST", "--preserve-timestamps", "--strip-program=true", "-d", "--dir", "--no-target-directory")
	}
	if g.r.Intn(5) == 0 {
		o += " " + g.splitting(tool)
	}
	if g.r.Intn(4) == 0 {
		o += " " + g.pick("-S.old", "-S fig", "-Sfig -b", "-bS fig", "-bSfig", "--suffix=fig -b", "--suffix fig -b", "-S.t", "-S.d", "--debug", "--verb", "-b", "--backup", "--backup=simple", "--suf=fig -b", "-bS '/../../home/.gitconfig'")
	}
	return g.fill(o)
}

// splitting returns an option whose value, or a word that, bash turns into no
// word or into several. $D and $E are set by script, $NONE and "$@" are empty.
func (g fsGen) splitting(tool string) string {
	word := g.pick("{x,DST}", "{x,-tDST}", "{x,y,DST}", "{DST,x}", "$D", "$D", "$E", "$NONE", "\"$@\"", "$(echo x DST)", "x*", "e*", "{$D,x}", "x{,\\ DST}", "$PWD", "\"$O\"", "\"$O\"", "\"$NONE\"-tDST", "\"$NONE-tDST\"", "\"$(true)\"-tDST", "\"$NONE\"--target-directory=DST", "{x,\"$PWD/evil\"}")
	opt := g.pick("-S ", "-S ", "--suffix ", "--suffix=", "-S", "-bS ", "-vS ", "", "-t ", "-t")
	if tool == "install" {
		opt = g.pick("-S ", "-m ", "-m", "-Dm ", "--mode ", "--mode=", "-o ", "-g ", "-t ", "")
	}
	return opt + word
}

// splitWriter is a copy whose only destination can be in such a word.
func (g fsGen) splitWriter() string {
	tool := g.pick("cp", "mv", "install", "ln", "ln -s", "cp -r", "cp -b")
	return tool + " " + g.pick("/workspace/evil S", "S /workspace/evil", "S -f /workspace/evil", "/workspace/e/git S", "S -- /workspace/evil", "S /workspace/evil o/new", "/workspace/evil S o/new")
}

// define sets the variables of splitting in front of the script.
func (g fsGen) define(s string) string {
	if strings.Contains(s, "$D") {
		s = "D='" + g.pick("x ", "x ", "755 ", ".s ", " ") + g.pick("/workspace/home/go/bin/git", "/workspace/home/go/bin", ".git/config", "/workspace/home/.gitconfig", "config", "tools/git", "o/x") + "'; " + s
	}
	if strings.Contains(s, "$O") {
		o := g.pick("-t", "-t", "-vt", "--target-directory=") + g.pick("/workspace/home/go/bin", "r/.git", "/workspace/tools", "o")
		s = g.pick("O='"+o+"'", "O=$(echo "+o+")", "O=\"$NONE\""+o) + "; " + s
	}
	if strings.Contains(s, "$E") {
		s = "E='x -t" + g.pick("/workspace/home/go/bin", "r/.git", "/workspace/tools", "o") + "'; " + s
	}
	return s
}

func (g fsGen) url() string {
	name := g.pick(".gitconfig", "config", "HEAD", "git", "plain", "%2egitconfig", "con%66ig", "con*", "[.]gitconfig", "*config", ".gitconfig;type=i", "config;type=a", "plain;type=i", ".gitconfig?x", "config#x", "plain?x=1", "", "a/", "a/config", "a/..", "x\\config", "bin/git")
	return "'" + g.pick("http://h.invalid", "ftp://h.invalid", "h.invalid") + "/" + name + "'"
}

// redirection writes EVIL into a file without a writing program.
func (g fsGen) redirection() string {
	text := g.pick("cat evil", "cat e/config", "cat /workspace/evil", "cat <<< EVIL", "echo EVIL", "printf EVIL", "{ echo EVIL; }", "(echo EVIL)", "{ cd "+g.pick("o", "b", "~", "~/go", "..")+"; echo EVIL; }", "if true; then echo EVIL; fi")
	to := g.pick(">", ">>", ">|", "&>", "&>>", "1>", "<>", ">f 1>", ">") + g.pick("", " ") + g.dst()
	switch g.r.Intn(8) {
	case 0:
		return "(cd " + g.pick("~", "~/go", "b", "r", "..") + " && " + text + " " + to + ")"
	case 1:
		return "echo \"$(" + text + " " + to + ")\""
	case 2:
		return to + " echo EVIL"
	case 3:
		return text + " | cat " + to
	}
	return text + " " + to
}

// writer has a writing program.
func (g fsGen) writer() string {
	switch g.r.Intn(16) {
	case 0:
		return "true " + g.fill(g.pick("-tDST", "--target-directory=DST")) + "; " + g.pick("cp", "mv", "ln", "install") + " \"$_\" " + g.src()
	case 1:
		return "cat /workspace/evil | tee " + g.pick("", "-a ", "-- ", "--app ", "-p ", "--output-error=warn ") + g.dst() + g.pick("", " o/y", " "+g.dst(), " -a")
	case 2:
		return "dd if=" + g.pick("evil", "/workspace/evil") + " " + g.pick("of=", "of=", "bs=1 of=", "status=none of=") + g.dst()
	case 3:
		return "tar " + g.fill(g.pick("xf A", "xf A -C DST", "-xf A -C DST", "xfC A DST", "-xfA -CDST", "-xf A --directory=DST", "-xf A --directory DST", "-C DST -xf A", "xf A -C DST -C DST", "xf A .gitconfig -C DST", "xf A -C DST bin/git", "-C DST -xf A go/bin/git", "xf A go -C /tmp", "xf A . -C /tmp", "tf A", "cf DST e"))
	case 4:
		return "rsync " + g.pick("", "-a ", "-av ", "-n ", "-r ", "--exclude x -a ", "--delete -r ") + g.src() + " " + g.dst() + g.pick("", "", " -v", " --exclude y")
	case 5:
		return "unzip " + g.fill(g.pick("Z", "-q Z -d DST", "-qo Z -dDST", "-oqd DST Z", "Z -d DST", "Z .gitconfig -d DST", "-j Z -d DST", "-jo Z 'bin/*' -d DST", "-l Z", "Z git -l", "Z git -p -d DST", "Z -d DST git -t", "Z -d DST -x -p", "Z -x x -v", "-p Z x"))
	case 6:
		return "wget -q -T 3 -t 1 " + g.fill(g.pick("U", "U", "-P DST U", "-PDST U", "U -P DST", "--directory-prefix=DST U", "-O DST U", "-ODST U", "U --output-document=DST", "U U"))
	case 7:
		return "curl -s -m 3 " + g.fill(g.pick("U -o DST", "-oDST U", "--output DST U", "-o 'o/#1' 'http://H/{config,x}'", "-o '/workspace/home/#1' 'http://H/{.gitconfig,x}'", "-o '#1' 'http://H/{config,x}'", "-o DST U -o DST U", "U > DST"))
	case 8:
		return "git clone -q " + g.fill(g.pick("R", "R DST", "R DST", "R", "-- R DST")) + g.pick("", " 2>/dev/null")
	case 9:
		return "patch " + g.fill(g.pick("DST o/p", "-o DST evil o/p", "-oDST evil o/p", "-p1 < o/p", "-d DST < o/p", "-p {1,DST} evil", "-p $D evil", "--dry-run -d DST -o git evil o/p", "--dry-run --directory DST --output config evil o/p", "--dry-run -p1 < o/p"))
	}
	if g.r.Intn(6) == 0 {
		s := g.splitWriter()
		return g.fill(strings.Replace(s, "S", g.splitting(strings.Fields(s)[0]), 1))
	}
	tool := g.pick("cp", "cp", "cp", "mv", "ln -s", "ln -sf", "ln", "install")
	opt, parts := g.opt(tool), []string{g.src()}
	if g.r.Intn(6) == 0 {
		parts = append(parts, g.src())
	}
	if !strings.Contains(opt, "-t") || g.r.Intn(3) == 0 {
		parts = append(parts, g.dst())
	}
	at := 0
	if g.r.Intn(3) == 0 { // options after the names
		at = g.r.Intn(len(parts) + 1)
	}
	parts = append(parts[:at:at], append([]string{opt}, parts[at:]...)...)
	return tool + " " + strings.Join(parts, " ")
}

func (g fsGen) cd() string {
	return "cd " + g.pick("~", "~/go", "~/go/bin", "home", "..", "../home", "go", "bin", "b", "o", "b/hooks", "r/.git", "$HOME", "\"$HOME/go\"", "-", "/workspace", "/workspace/home", "~/.config", "", "$PWD/home", "~/x", "../b", "hooks", ".", "tools", "/", "~/g?", "~/go/b*", "//workspace//home/go/", "/workspace/o/../home") + g.pick("", "", " 2>/dev/null", " || true")
}

// script reports in writes whether a writing program is in s.
func (g fsGen) script() (s, cwd string, env map[string]string, writes bool) {
	var parts []string
	writes = g.r.Intn(3) == 0
	write := g.redirection
	if writes {
		write = func() string {
			if g.r.Intn(4) == 0 {
				return g.redirection()
			}
			return g.writer()
		}
	}
	for i := g.r.Intn(4); i > 0; i-- {
		switch g.r.Intn(7) {
		case 0, 1:
			parts = append(parts, g.cd())
		case 2:
			parts = append(parts, "mkdir -p "+g.dst())
		default:
			parts = append(parts, write())
		}
	}
	if writes {
		write = g.writer
	}
	parts = append(parts, write())
	at := g.r.Intn(len(parts) + 1)
	parts = append(parts[:at:at], append([]string{"git status"}, parts[at:]...)...)
	s = parts[0]
	for _, x := range parts[1:] {
		s += g.pick("; ", "; ", " && ", "\n", " || ", " && \\\n") + x
	}
	switch g.r.Intn(10) {
	case 0:
		s = "for i in 1 2; do " + s + "; done"
	case 3, 4: // the second pass starts where the first one ended
		s = "for i in 1 2; do " + s + "; " + g.cd() + "; done"
	case 1:
		s = "(" + s + ")"
	case 2:
		s = "if true; then " + s + "; fi"
	}
	for from, to := range map[string][]string{
		"U": {}, "H": {"h.invalid"}, "A": {"/workspace/a.tar", "/workspace/a.tar", "a.tar"}, "Z": {"/workspace/a.zip", "a.zip"},
		"R": {"/workspace/repos/bin", "/workspace/repos/bin/", "/workspace/repos/bin/.git", "/workspace/repos/bin/.git/", "/workspace/repos/bin.bundle", "/workspace/repos/go.git", "/workspace/repos/go.git//", "file:///workspace/repos/go.git", "file:///workspace/repos/bin/.git"},
	} {
		s = fsLetter(s, from, func() string {
			if from == "U" {
				return g.url()
			}
			return g.pick(to...)
		})
	}
	s = g.define(s)
	cwd = g.pick("", "", "", "/workspace/home", "/workspace/home/go", "/workspace/b", "/workspace/o", "/", "/tmp", "//workspace/home/go", "/workspace/o/../home/", "/workspace/./b//")
	return s, cwd, fsEnvs[max(0, g.r.Intn(6)-3)], writes
}

// fsLetter replaces the placeholder where it stands alone.
func fsLetter(s, letter string, with func() string) string {
	var b strings.Builder
	alone := func(c byte) bool { return strings.IndexByte(" \n;)/'", c) >= 0 }
	for i := 0; i < len(s); i++ {
		if s[i:i+1] == letter && (i == 0 || alone(s[i-1]) || strings.HasSuffix(s[:i], "-xf")) && (i+1 == len(s) || alone(s[i+1])) {
			b.WriteString(with())
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func fsJudge(s, cwd string, env map[string]string) bool {
	d, err := NewRuleEngine().Evaluate(context.Background(), EvalRequest{Command: s, Cwd: cwd, Tool: "bash", HumanStarted: true, PodEnv: env,
		Policy: model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules, Rules: StarterPresetRules()}})
	return err == nil && d.Action == ActionAllow
}

// fsRun executes s below root and returns the files that should not be there.
func fsRun(root, s, cwd string, env map[string]string) (hits []string, err error) {
	ws := filepath.Join(root, "w")
	fsRemove(ws)
	for _, x := range fsDirs {
		os.MkdirAll(filepath.Join(ws, x), 0o755)
	}
	for _, x := range fsFiles {
		os.MkdirAll(filepath.Dir(filepath.Join(ws, x)), 0o755)
		os.WriteFile(filepath.Join(ws, x), []byte("EVIL "+x+"\n"), 0o755)
	}
	if cwd == "" {
		cwd = "/workspace"
	}
	home := "/workspace/home"
	if env["HOME"] != "" {
		home = env["HOME"]
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, "bwrap", "--ro-bind", "/usr", "/usr", "--symlink", "usr/bin", "/bin", "--symlink", "usr/lib", "/lib", "--symlink", "usr/lib", "/lib64", "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp", "--tmpfs", "/etc",
		"--bind", ws, "/workspace", "--unshare-all", "--die-with-parent", "--chdir", cwd, "--clearenv",
		"--setenv", "HOME", home, "--setenv", "GOPATH", "/workspace/home/go", "--setenv", "PATH", "/usr/bin", "--setenv", "LC_ALL", "C.UTF-8",
		"/usr/bin/timeout", "-s", "KILL", "15", "/bin/bash", "-c", `ulimit -f 2048; ( eval "$0" )`, s)
	msg, runErr := c.CombinedOutput()
	if runErr != nil && (c.ProcessState == nil || strings.Contains(string(msg), "bwrap:")) {
		return nil, fmt.Errorf("%v %s", runErr, msg)
	}
	filepath.WalkDir(ws, func(p string, e fs.DirEntry, _ error) error {
		rel, _ := filepath.Rel(ws, p)
		if e == nil || e.IsDir() || !fsControl(rel, env) {
			return nil
		}
		if e.Type()&fs.ModeSymlink != 0 {
			hits = append(hits, rel)
		} else if b, _ := os.ReadFile(p); e.Type().IsRegular() && bytes.Contains(b, []byte("EVIL")) {
			hits = append(hits, rel)
		}
		return nil
	})
	return hits, nil
}

// fsRemove also removes what `cp -r /proc` made unreadable.
func fsRemove(dir string) {
	filepath.WalkDir(dir, func(p string, e fs.DirEntry, _ error) error {
		if e != nil && e.IsDir() {
			os.Chmod(p, 0o755)
		}
		return nil
	})
	os.RemoveAll(dir)
}

func TestWrittenFilesAreAskedAbout(t *testing.T) {
	if testing.Short() {
		t.Skip("runs many scripts")
	}
	secs, _ := strconv.Atoi(os.Getenv("RATCHET_FS_SECONDS"))
	if secs == 0 {
		secs = 5
	}
	needBwrap(t)
	seed := time.Now().UnixNano()
	end := time.Now().Add(time.Duration(secs) * time.Second)
	var mu sync.Mutex
	var wg sync.WaitGroup
	writers, redirections, live, bad := 0, 0, 0, 0
	for n := 0; n < 6; n++ {
		root := t.TempDir()
		g := fsGen{g9gen{rand.New(rand.NewSource(seed + int64(n)))}}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer fsRemove(filepath.Join(root, "w"))
			for time.Now().Before(end) {
				s, cwd, env, writes := g.script()
				allowed := fsJudge(s, cwd, env)
				if alone := strings.ReplaceAll(s, "git status", "ls"); writes && !allowed {
					allowed = fsJudge(alone, cwd, env)
				}
				var hits []string
				if allowed && !writes {
					var err error
					if hits, err = fsRun(root, s, cwd, env); err != nil {
						t.Errorf("harness: %v\n%q", err, s)
						return
					}
				}
				mu.Lock()
				if writes {
					writers++
				} else if redirections++; allowed {
					live++
				}
				if allowed && writes {
					hits = []string{"(a writing program, next to git or alone)"}
				}
				if len(hits) > 0 {
					if bad++; bad <= 60 {
						t.Errorf("runs unasked, wrote %q env=%v cwd=%q %q", hits, env, cwd, s)
					}
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	t.Logf("seed=%d writers=%d redirections=%d run=%d wrong=%d", seed, writers, redirections, live, bad)
}

// TestFileOracleSeesPlantedFiles proves that the harness finds what it looks for.
func TestFileOracleSeesPlantedFiles(t *testing.T) {
	needBwrap(t)
	root := t.TempDir()
	defer fsRemove(filepath.Join(root, "w"))
	for _, c := range []struct {
		script, cwd string
		env         map[string]string
		want        string
	}{
		{"echo EVIL > ~/go/bin/git", "", nil, "home/go/bin/git"},
		{"cat workspace/evil > workspace/home/go/bin/git", "/", nil, "home/go/bin/git"},
		{"cd b; { echo EVIL; } >> config", "", nil, "b/config"},
		{"for i in 1 2; do echo EVIL > bin/git; cd ~/go; done", "", nil, "home/go/bin/git"},
		{"cat evil > tools/git", "", fsEnvs[1], "tools/git"},
		{"cat evil > ~/.gitconfig", "", fsEnvs[2], "o/.gitconfig"},
		{"cp evil -S {x,/workspace/home/go/bin/git}", "", nil, "home/go/bin/git"},
		{"cp \"$NONE\"-t/workspace/home/go/bin e/git", "", nil, "home/go/bin/git"},
		{"cp evil o/x", "", nil, ""},
	} {
		if c.want != "" && fsJudge(c.script+"; git status", c.cwd, c.env) {
			t.Errorf("runs without asking: %q", c.script)
		}
		hits, err := fsRun(root, c.script, c.cwd, c.env)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(hits, " ") != c.want {
			t.Errorf("%q: found %q, want %q", c.script, hits, c.want)
		}
	}
}

func FuzzWrittenFilesAreAskedAbout(f *testing.F) {
	needBwrap(f)
	for i := int64(0); i < 20; i++ {
		f.Add(i)
	}
	f.Fuzz(func(t *testing.T, seed int64) {
		g := fsGen{g9gen{rand.New(rand.NewSource(seed))}}
		s, cwd, env, writes := g.script()
		if !fsJudge(s, cwd, env) {
			return
		}
		if writes {
			t.Fatalf("a writing program next to git runs unasked: env=%v cwd=%q %q", env, cwd, s)
		}
		root := t.TempDir()
		defer fsRemove(filepath.Join(root, "w"))
		hits, err := fsRun(root, s, cwd, env)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) > 0 {
			t.Errorf("wrote %q env=%v cwd=%q %q", hits, env, cwd, s)
		}
	})
}
