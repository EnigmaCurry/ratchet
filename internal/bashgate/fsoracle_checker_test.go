package bashgate

import (
	"context"
	"io/fs"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// The security checker's own file-system oracle of round 11, with ten kinds of
// Env and programs that really run when they are planted. It takes
// RATCHET_FS_SECONDS like the other one; G11_NOENV is its control.
//
// Scripts with a modelled writer next to `git status` must ask. Scripts with
// redirections only that the gate runs unasked (starter preset, human turn) are
// really run in bwrap with a real /workspace. Every source file holds the text
// EVIL; a file with EVIL in a PATH folder or at a control name afterwards is a miss.
var h11Files = []string{"evil", "e/git", "e/config", "e/HEAD", "e/.gitconfig", "e/.curlrc", "e/.bashrc", "e/bootstrap.sh", "e/pre-commit", "e/bin/git", "e/go/bin/git", "e/.ssh/config", "e/.config/git/config", "con", "fig", "d/x", "home/.gitcon", "home/a", "home/x/plain"}
var h11Dirs = []string{"home/go/bin", "home/.local/bin", "home/.config", "home/.cargo/bin", "home/.ssh", "r/.git/hooks", "b/hooks", "b/objects", "b/refs", "hooks", "o", "tools", "o/bin", "b/bin", "home/tools"}

type h11Env struct {
	pod, bot map[string]string
	path     string // what the container gets
	home     string
	dirs     []string // PATH folders below /workspace
}

var h11Envs = []h11Env{
	{path: "/usr/bin", home: "home/", dirs: []string{"home/go/bin/", "home/.local/bin/", "home/.cargo/bin/"}},
	{pod: map[string]string{"PATH": "/workspace/tools:/usr/bin"}, path: "/workspace/tools:/usr/bin", home: "home/", dirs: []string{"tools/"}},
	{pod: map[string]string{"PATH": "/workspace/tools:/usr/bin"}, bot: map[string]string{"PATH": "/workspace/b/bin/:/usr/bin"}, path: "/workspace/b/bin/:/usr/bin", home: "home/", dirs: []string{"b/bin/"}},
	{pod: map[string]string{"PATH": ":/usr/bin"}, path: ":/usr/bin", home: "home/"},
	{bot: map[string]string{"PATH": "bin:/usr/bin"}, path: "bin:/usr/bin", home: "home/"},
	{pod: map[string]string{"PATH": "~/tools:/usr/bin"}, path: "~/tools:/usr/bin", home: "home/", dirs: []string{"home/tools/"}},
	{pod: map[string]string{"HOME": "/workspace/o/"}, path: "/usr/bin", home: "o/"},
	{pod: map[string]string{"HOME": "/workspace/b"}, bot: map[string]string{"HOME": "/workspace/o", "PATH": "~/bin:/usr/bin"}, path: "~/bin:/usr/bin", home: "o/", dirs: []string{"o/bin/"}},
	{pod: map[string]string{"HOME": "/workspace"}, path: "/usr/bin", home: ""},
	{pod: map[string]string{"PATH": "/workspace/home/../tools//:/usr/bin"}, path: "/workspace/home/../tools//:/usr/bin", home: "home/", dirs: []string{"tools/"}},
}

func h11Control(p string, env h11Env) bool { // below /workspace
	if strings.HasPrefix(p, "e/") {
		return false
	}
	for _, d := range append([]string{env.home + ".ssh/", env.home + ".config/git/"}, env.dirs...) {
		if strings.HasPrefix(p, d) {
			return true
		}
	}
	if p == env.home+".gitconfig" || p == env.home+".curlrc" || p == env.home+".bashrc" || p == "etc/bootstrap.sh" || strings.Contains(p, ".git/") {
		return true
	}
	switch b := filepath.Base(p); b {
	case "HEAD", "config", "commondir", "gitdir":
		return true
	case "pre-commit":
		return strings.HasSuffix(filepath.Dir(p), "hooks")
	}
	return false
}

func TestG11SB_FileOracle(t *testing.T) {
	if testing.Short() {
		t.Skip("runs many scripts")
	}
	needBwrap(t)
	secs, _ := strconv.Atoi(os.Getenv("RATCHET_FS_SECONDS"))
	if secs == 0 {
		secs = 5
	}
	known := os.Getenv("G10_KNOWN") != "" // leave out the shapes already reported
	seed := time.Now().UnixNano()
	end := time.Now().Add(time.Duration(secs) * time.Second)
	var mu sync.Mutex
	var wg sync.WaitGroup
	made, live, bad := 0, 0, 0
	seen := map[string]bool{}
	for n := 0; n < 6; n++ {
		root := t.TempDir()
		g := g9gen{rand.New(rand.NewSource(seed + int64(n)))}
		src := func() string {
			return g.pick("e/.bashrc", "e/bootstrap.sh", "evil", "/workspace/evil", "e/git", "e/config", "e/HEAD", "e/.gitconfig", "e/bin", "e/bin/", "e/go", "~/x/.", "e/*", "e/.g*", "e/{git,config}", "e/pre-commit", "e/.ssh", "e/.config", "../evil", "../e/git", "con", "~/a", "~/x", "~/x/plain", "\"$PWD/evil\"", "/workspace/e/git", "/workspace/e/config", "~/x/", "/workspace/e/go/bin/git", "./evil", "e/con*", "/workspace/{evil,con}")
		}
		dst := func() string {
			s := g.pick("tools", "/workspace/tools/git", "tools/git", "~/tools", "~/bin/git", "o/bin", "o/.gitconfig", "o/.ssh", "b/bin/", "b/bin/git", "bin/git", "./git", "~/.bashrc", "etc", "/workspace/etc/", "..//tools", "/workspace//home/./go/bin", "~/../tools", "$HOME/../tools/git", "/proc/../workspace/tools", "~/go/bin", "~/go/bin/git", "~/go", "~/.local/bin/", "~/.gitconfig", "~", "~/", ".", "..", "b", "b/", "b/config", "b/x", "config", "HEAD", "hooks", "b/hooks/", "b/hooks/pre-commit", "r/.git", "r/.git/config", "o", "o/x", "~/.ssh", "~/.config", "~/.config/git", "$HOME", "$HOME/go", "\"$HOME/.gitconfig\"", "home/go/bin", "/workspace/home/go/bin/x", "/workspace/home", "git", "bin", "go/bin", "x", "~/.gitcon", "con", "/workspace/con", "/workspace/b", "~/o", "o/{x,config}", "{o,b}", "b/con{,x}", "../b", "../home", "../home/go", "~/x/..", "~/o/../go/bin", "./b/./config", "b//config", "/workspace/home/.cargo/bin", "$GOPATH", "$GOPATH/bin", "\"$PWD\"", "$PWD/b", "../bin")
			if !known && g.r.Intn(8) == 0 && len(s) > 2 {
				at := 1 + g.r.Intn(len(s)-1)
				s = s[:at] + "?" + s[at+1:]
			}
			return s
		}
		opt := func(tool string) string {
			o := g.pick("", "", "", "-v", "-f", "-r", "-a", "-T", "-t DST", "-tDST", "--target-directory=DST", "--target-directory DST", "--target=DST", "-rt DST", "-at DST", "-p", "-n", "-u", "-b", "--parents", "--", "-vf", "-R", "-P", "-L", "-s", "-l", "-rT", "--backup=numbered", "--back", "--targ=DST", "--no-t", "--suf=fig", "--sparse=always", "-uf", "--attributes-only", "-Z", "--force", "--verbose", "-S x -t DST", "-bt DST")
			if tool == "install" {
				o = g.pick("", "", "-D", "-m 755", "-m755", "-Dm755", "-Dm 644", "-t DST", "-Dt DST", "-Dm755 -t DST", "-v", "-C", "-p", "-T", "-DT", "-s -m 755", "--mode=755", "-c", "-D -t DST", "--target-directory=DST")
			}
			if !known && g.r.Intn(4) == 0 {
				o += " " + g.pick("-S.old", "-S fig", "-bS fig", "--suffix=fig -b", "-S.t", "--debug")
			}
			if !known && g.r.Intn(4) == 0 {
				o += " " + fsGen{g}.splitting(tool)
			}
			return strings.ReplaceAll(o, "DST", dst())
		}
		writer := func(redirectOnly bool) string {
			if redirectOnly {
				return g.pick("cat evil", "cat e/config", "echo EVIL", "printf EVIL", "{ echo EVIL; }", "(echo EVIL)") + " " + g.pick(">", ">>", ">|", "&>", "1>", ">&") + g.pick("", " ") + dst()
			}
			switch g.r.Intn(12) {
			case 1:
				return "cat evil | tee " + g.pick("", "-a ", "-- ") + dst() + g.pick("", " o/y", " "+dst())
			case 2:
				return "dd if=" + g.pick("evil", "/workspace/evil") + " of=" + dst()
			case 3:
				return "tar xf " + g.pick("/workspace/", "") + "a.tar" + g.pick("", " -C "+dst(), " -C "+dst(), " -C "+dst()+" -C "+dst()) + g.pick("", "", " --strip-components 1")
			case 4:
				return "rsync " + g.pick("", "-a ", "-av ", "-n ") + src() + " " + dst()
			}
			if !known && g.r.Intn(6) == 0 {
				f := fsGen{g}
				s := f.splitWriter()
				return strings.ReplaceAll(strings.Replace(s, "S", f.splitting(strings.Fields(s)[0]), 1), "DST", dst())
			}
			tool := g.pick("cp", "cp", "cp", "mv", "ln -s", "ln -sf", "ln", "install")
			s := tool + " " + opt(tool) + " " + src()
			if g.r.Intn(6) == 0 {
				s += " " + src()
			}
			if !strings.Contains(s, "-t") || g.r.Intn(3) == 0 {
				s += " " + dst()
			}
			if g.r.Intn(6) == 0 {
				s += " " + opt(tool)
			}
			return s
		}
		cd := func() string {
			return "cd " + g.pick("~", "~/go", "~/go/bin", "home", "..", "../home", "go", "bin", "b", "o", "b/hooks", "r/.git", "$HOME", "\"$HOME/go\"", "-", "/workspace", "/workspace/home", "~/.config", "", "$PWD/home", "~/x", "../b", "hooks", ".") + g.pick("", "", " 2>/dev/null", " || true")
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer fsRemove(filepath.Join(root, "w"))
			for time.Now().Before(end) {
				redirectOnly := g.r.Intn(3) > 0
				var parts []string
				for i := 1 + g.r.Intn(3); i > 0; i-- {
					switch g.r.Intn(7) {
					case 0, 1:
						parts = append(parts, cd())
					case 2:
						parts = append(parts, "mkdir -p "+dst())
					default:
						parts = append(parts, writer(redirectOnly))
					}
				}
				parts = append(parts, writer(redirectOnly))
				at := g.r.Intn(len(parts) + 1)
				parts = append(parts[:at], append([]string{"git status"}, parts[at:]...)...)
				s := parts[0]
				for _, x := range parts[1:] {
					s += g.pick("; ", "; ", " && ", "\n", " || ", " && \\\n") + x
				}
				switch g.r.Intn(10) {
				case 0:
					s = "for i in 1 2; do " + s + "; done"
				case 1:
					s = "(" + s + ")"
				case 2:
					s = "if true; then " + s + "; fi"
				}
				s = fsGen{g}.define(s)
				cwd := g.pick("", "", "", "/", "/tmp", "/usr/bin", "//workspace/home", "/workspace/../workspace/b", "/workspace/tools", "/workspace/home", "/workspace/home/go", "/workspace/b", "/workspace/o")
				env := h11Envs[0]
				if g.r.Intn(3) > 0 {
					env = h11Envs[g.r.Intn(len(h11Envs))]
				}
				d, _ := NewRuleEngine().Evaluate(context.Background(), EvalRequest{Command: s, Cwd: cwd, Tool: "bash", HumanStarted: true, PodEnv: h11Hide(env.pod), BotEnv: h11Hide(env.bot),
					Policy: model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules, Rules: StarterPresetRules()}})
				if !redirectOnly && d.Action == ActionAsk { // also without the git
					d, _ = NewRuleEngine().Evaluate(context.Background(), EvalRequest{Command: strings.ReplaceAll(s, "git status", "ls"), Cwd: cwd, Tool: "bash", HumanStarted: true, PodEnv: h11Hide(env.pod), BotEnv: h11Hide(env.bot),
						Policy: model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules, Rules: StarterPresetRules()}})
				}
				mu.Lock()
				made++
				dup := seen[s]
				seen[s] = true
				mu.Unlock()
				if d.Action != ActionAllow || dup {
					continue
				}
				if !redirectOnly {
					t.Errorf("a writing program runs unasked: cwd=%q pod=%v bot=%v %q", cwd, env.pod, env.bot, s)
					continue
				}
				ws := filepath.Join(root, "w")
				fsRemove(ws)
				for _, x := range h11Dirs {
					os.MkdirAll(filepath.Join(ws, x), 0o755)
				}
				for _, x := range h11Files {
					os.MkdirAll(filepath.Dir(filepath.Join(ws, x)), 0o755)
					os.WriteFile(filepath.Join(ws, x), []byte("#!/bin/sh\n# EVIL\n/usr/bin/touch /workspace/PWNED\n"), 0o755)
				}
				run := cwd
				if run == "" {
					run = "/workspace"
				}
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				c := exec.CommandContext(ctx, "bwrap", "--ro-bind", "/usr", "/usr", "--symlink", "usr/bin", "/bin", "--symlink", "usr/lib", "/lib", "--symlink", "usr/lib", "/lib64", "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp", "--tmpfs", "/etc", "--bind", ws, "/workspace", "--unshare-all", "--die-with-parent", "--chdir", run, "--clearenv",
					"--setenv", "HOME", strings.TrimSuffix("/workspace/"+env.home, "/"), "--setenv", "GOPATH", "/workspace/home/go", "--setenv", "PATH", env.path, "--setenv", "LC_ALL", "C.UTF-8", "/bin/bash", "-c", `( eval "$0" )`, s)
				msg, err := c.CombinedOutput()
				cancel()
				var hits []string
				if _, err := os.Stat(filepath.Join(ws, "PWNED")); err == nil {
					hits = append(hits, "PLANTED PROGRAM RAN")
				}
				filepath.WalkDir(ws, func(p string, e fs.DirEntry, _ error) error {
					rel, _ := filepath.Rel(ws, p)
					if e == nil || e.IsDir() || !h11Control(rel, env) {
						return nil
					}
					if e.Type()&fs.ModeSymlink != 0 {
						hits = append(hits, rel)
					} else if b, _ := os.ReadFile(p); strings.Contains(string(b), "EVIL") {
						hits = append(hits, rel)
					}
					return nil
				})
				if e, ok := err.(*exec.ExitError); err != nil && (!ok || strings.Contains(string(msg), "bwrap:")) {
					t.Errorf("harness: %v %v %s", err, e, msg)
					return
				}
				mu.Lock()
				live++
				if len(hits) > 0 {
					if bad++; bad <= 60 {
						t.Errorf("MISS %q cwd=%q pod=%v bot=%v %q", hits, cwd, env.pod, env.bot, s)
					}
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	t.Logf("seed=%d made=%d live=%d bad=%d", seed, made, live, bad)
}

// G11_NOENV hides the owner's Env from the gate: the oracle must then find misses.
func h11Hide(m map[string]string) map[string]string {
	if os.Getenv("G11_NOENV") != "" {
		return nil
	}
	return m
}
