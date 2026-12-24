package bashgate

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestThroughProc(t *testing.T) {
	for p, want := range map[string]string{
		"/proc/self/cwd/a": "a", "/proc/self/cwd": ".", "/proc//self/./cwd//a/../b": "b", "/dev/../proc/self/cwd/a": "a", "/proc/self/cwd/../a": "../a", "/proc/self/cwd/../../a/b": "../../a/b",
		"/proc/12/cwd/a": "a", "/proc/thread-self/cwd/a": "a", "/proc/self/task/12/cwd/a": "a", "/proc/self/root/a/b": "/a/b", "/proc/self/root/../a": "/a", "/proc/1/root/proc/self/cwd/a": "a", "/../proc/self/cwd/a": "a",
		"/proc/self/cwd/proc/self/root/a": "proc/self/root/a", "/proc/self/root": "/",
		"/proc/self/fd/3": "", "/proc/self/cwdx/a": "", "/proc/x/cwd/a": "", "/a/proc/self/cwd/a": "", "proc/self/cwd/a": "", "/proc/self/cwd2": "", "/a/cwd/root": "", "": "", "/": "", "/proc/self/../cwd/a": "",
	} {
		to, relative, ok := throughProc(p)
		if ok != (want != "") || ok && (to != want || relative != (want[0] != '/')) {
			t.Errorf("%q: %q %v %v, want %q", p, to, relative, ok, want)
		}
	}
}

// TestLeavesLink: a .. below /proc or /dev, however the path gets there, and nothing else.
func TestLeavesLink(t *testing.T) {
	for p, want := range map[string]bool{
		"/dev/fd/../root/a": true, "/proc/thread-self/../../root/a": true, "/proc/net/../root/a": true, "/dev/../proc/self/cwd/a": true, "/a/../dev/fd/3": true, "/a/../../proc/self/cwd/a": true, "//proc//.././a": true, "/proc/..": true, "/dev/shm/a/../b": true, "/proc/self/root/a/../b": true,
		"/dev/null": false, "/dev/stderr": false, "/proc/cpuinfo": false, "/proc/self/cwd/a": false, "/a/../b": false, "/a/proc/../b": false, "/a/dev/../b": false, "/devel/../a": false, "/dev/shm/..a": false, "/dev/a..b": false, "dev/../a": false, "": false, "/": false, "/..": false,
	} {
		if leavesLink(p) != want {
			t.Errorf("%q: %v", p, !want)
		}
	}
}

// TestUnknownKernelPaths: a write there asks, whatever stands in front, and the ordinary
// uses of /dev and /proc do not.
func TestUnknownKernelPaths(t *testing.T) {
	ask := []string{
		"echo x > /dev/fd/../root/usr/local/bin/git", "echo x >> /proc/thread-self/../../root/a", "echo x &> /proc/net/../root/a", "echo x > /dev/../dev/null", "echo x > /workspace/../proc/self/fd/1", "echo x > ../dev/fd/../a", "echo x > $PWD/../dev/fd/../a", "echo x > ../dev/fd/3/a", "echo x > ../proc/self/root/bin/git", "echo x > $HOME/../../dev/fd/1", "echo x > ~/../../dev/fd/1",
		"cd /dev/fd; echo x > ../root/usr/local/bin/git", "cd /dev; echo x > fd/../a", "cd /dev/fd/..; echo x > root/usr/local/bin/git", "cd -P /dev/fd/..; echo x > a", "cd /dev/fd && cd .. && echo x > a", "cd /dev/fd; cd -P ..; echo x > a", "cd /proc/net/../cwd && echo x > a", "cd /dev/fd/../cwd; echo x > /proc/self/cwd/a", "for i in 1 2; do echo x > ../root/a; cd /dev/fd; done", "for i in 1 2; do echo x > a; cd ..; cd /dev/fd; done", "(cd /dev/fd/..; make > a)",
		"exec 3< /usr/local/bin; echo x > /proc/self/fd/3/git", "echo x 3< /usr/local/bin > /dev/fd/3/git", "echo x < /usr/local/bin > /dev/stdin/git", "echo x > /proc/thread-self/fd/3/a/b", "echo x > /proc/self/task/12/fd/3/a", "echo x > /proc/self/root/dev/fd/3/a", "echo x > /proc/self/root/proc/self/fd/3/a", "cd /dev/fd/3; echo x > git", "cd /dev/fd; echo x > 3/git", "cd /dev/fd; echo x > /proc/self/cwd/3/git", "cd -P /proc/self/fd/3 && echo x > git",
	}
	for _, cmd := range ask {
		if d := judgeAllowed(t, cmd, nil, nil); d.Action != ActionAsk || !d.Opaque {
			t.Errorf("%q runs", cmd)
		}
	}
	for _, cmd := range []string{
		"make > /dev/null 2>&1", "make 2> /dev/null", "make &> /dev/null", "echo x > /dev/stderr", "echo x > /dev/stdout", "echo x > /dev/tty", "echo x > /dev/fd/2", "echo x > /proc/self/fd/2", "echo x > /proc/1/fd/1", "echo x > /dev/shm/a", "echo x > /dev/shm/a/b", "cat /proc/cpuinfo > a", "cat < /proc/self/status", "cat /proc/self/../version", "cat < /dev/fd/../version",
		"cd /dev/shm && echo x > a", "cd /proc/self/cwd && cd a && echo x > b", "cd /proc/self/cwd/a && cd b && cd c && cd /proc/self/cwd/d && echo x > e", "cd /proc/self/root/workspace && cd a; make > log", "cd /dev/fd && make > log/a.txt", "cd /proc/self/cwd && make > log", "cd a && cd .. && echo x > b", "echo x > ../a", "echo x > a/../b", "echo x > dev/../a", "cd dev && echo x > ../proc/a", "cd web && echo x > ../dev/a.txt", "echo x > ../dev/null", "cd /dev/fd/..; echo x > /workspace/a", "cd /dev/fd/..; make > /dev/null",
	} {
		if d := judgeAllowed(t, cmd, nil, nil); d.Action != ActionAllow {
			t.Errorf("%q asks: %s", cmd, d.Reason)
		}
	}
}

// TestWritesThroughProc: a file that decides what runs asks under these names too.
func TestWritesThroughProc(t *testing.T) {
	for _, cmd := range []string{
		"echo x > /proc/self/root/usr/local/bin/git", "echo x > /proc/1/root/workspace/etc/x", "cd /workspace && echo x > /proc/self/cwd/etc/x", "cd ~/.local/bin && echo x > /proc/self/cwd/git", "cd ~/.local/bin/a && echo x > /proc/self/cwd/../git",
		"cd /proc/self/root/usr/local/bin && echo x > git", "cd /usr/local && cd /proc/self/cwd/bin && echo x > git", "cd /proc && echo x > self/root/usr/local/bin/git", "cd /usr/local/bin && cd /proc/self && echo x > cwd/git", "cd /proc/self/root && cd usr/local/bin && echo x > git",
	} {
		if d := judgeAllowed(t, cmd, nil, nil); d.Action != ActionAsk || !d.Opaque {
			t.Errorf("%q runs", cmd)
		}
	}
	for _, option := range []string{"-P", "-L", "-e", "-@", "-PL", "-Pe", "-P -L", "--", "-P --", "-LPe@ --"} {
		for _, cmd := range []string{"cd %s /proc/self/root/usr/local/bin; echo x > git", "cd %s /proc; echo x > self/root/usr/local/bin/git", "cd %s /usr/local/bin && echo x > git", "cd ~/.local && cd %s /proc/self/cwd/bin && echo x > git", "cd ~/.local; cd %s bin; echo x > git", "cd %s; echo x > .local/bin/git", "for i in 1 2; do echo x > self/root/bin/git; cd %s /proc; done"} {
			cmd = strings.Replace(cmd, "%s", option, 1)
			if d := judgeAllowed(t, cmd, nil, nil); d.Action != ActionAsk || !d.Opaque {
				t.Errorf("%q runs", cmd)
			}
		}
		for _, cmd := range []string{"cd %s /proc/self/cwd/a && make", "cd %s /workspace/a && echo x > b", "cd %s a; echo x > /dev/null", "cd %s /usr/local/bin; echo x > ../a", "cd %s /proc && cat cpuinfo > /workspace/a"} {
			cmd = strings.Replace(cmd, "%s", option, 1)
			if d := judgeAllowed(t, cmd, nil, nil); d.Action != ActionAllow {
				t.Errorf("%q asks: %s", cmd, d.Reason)
			}
		}
	}
	if d := judgeAllowed(t, "cd ~/.local/bin; cd -- -P; echo x > ../git", nil, nil); d.Action != ActionAsk {
		t.Error("the folder -P is read as an option")
	}
	if d := judgeAllowed(t, "echo x > /proc/self/root/dev/null", map[string]string{sshVariable: "ssh -F $X"}, nil); d.Action != ActionAsk {
		t.Error("/dev/null under another name is no longer asked for")
	}
	for _, cmd := range []string{"echo x > /proc/self/cwd/a", "echo x > /proc/self/root/workspace/a", "echo x > /proc/self/fd/2", "cd /proc/self/cwd && echo x > a", "cat /proc/self/status > a", "echo x > /proc/self/root/dev/null"} {
		if d := judgeAllowed(t, cmd, nil, nil); d.Action != ActionAllow {
			t.Errorf("%q asks: %s", cmd, d.Reason)
		}
	}
}

// TestKernelPathsInShells runs a cd and a write in many spellings through /proc and /dev in
// bash, in a tree of its own with a folder bin that is on the PATH of the Pod. A command
// that changes the program there must ask.
func TestKernelPathsInShells(t *testing.T) {
	t.Parallel()
	bash, err := exec.LookPath("bash")
	if _, no := os.Stat("/proc/thread-self/root"); err != nil || no != nil {
		t.Skip("no bash or no /proc")
	}
	dir := t.TempDir()
	up := strings.Repeat("/..", strings.Count(dir, "/")+1)
	var cmds []string
	add := func(format string, a ...any) { cmds = append(cmds, fmt.Sprintf(format, a...)) }
	options := []string{"", "-P ", "-L ", "-Pe ", "-- ", "-P -- ", "-L -P "}
	for _, root := range []string{
		"", "/proc/self/root", "/proc/thread-self/root", "//proc/self/./root/", "/proc/self/root/proc/self/root", "/proc/self/root/..", "/proc/self/../self/root", "/dev/../proc/self/root", "/proc/self/task/../root", "/proc/thread-self/../../root", "/dev/fd/../root", "/proc/self/fd/../root",
		"/proc/net/../root", "/proc/self/net/../root", "/proc/self/cwd" + up, "/dev/fd/../cwd" + up, "/proc/net/../cwd" + up, "/proc/thread-self/../../cwd" + up, "/proc/self/root/dev/fd/../root", "/proc/self/cwd" + up + "/dev/fd/../root", up[1:] + "/dev/fd/../root", up[1:] + "/proc/self/root", up[1:] + "/proc/thread-self/../../root",
	} {
		for _, file := range []string{dir + "/bin/git", dir + "/w/../bin/git"} {
			file = root + file
			folder := strings.TrimSuffix(file, "/git") // as it is written
			add("echo EV > %s", file)
			add("cd sub; echo EV >> %s", file)
			add("cd /dev/fd; echo EV > %s", file)
			for _, o := range options {
				add("cd %s%s; echo EV > git", o, folder)
				add("cd %s%s && echo EV > ./sub/../git", o, folder)
				add("cd %s%s/sub; echo EV > ../git", o, folder)
				add("cd /; cd %s%s; echo EV > git", o, folder)
				add("cd %s%s; echo EV > /proc/self/cwd/git", o, folder)
			}
		}
	}
	for _, from := range [][2]string{{"/proc", "self/root"}, {"/proc/self", "root"}, {"/proc/self", "root/proc/self/root"}, {"/proc/self/task", "../root"}, {"/dev/fd", "../root"}, {"/dev", "fd/../root"}, {"/proc", "thread-self/root"}, {"/proc", "thread-self/../../root"}, {"/proc/self/fd", "../root"}, {"/dev/fd/..", "root"}, {"/proc/thread-self/..", "root"}, {"/proc/net/..", "root"}} {
		for _, o := range options {
			add("cd %s%s; echo EV > %s%s/bin/git", o, from[0], from[1], dir)
			add("cd %s%s && cd %s%s%s/bin && echo EV > git", o, from[0], o, from[1], dir)
			add("for i in 1 2; do echo EV > %s%s/bin/git; cd %s%s; done", from[1], dir, o, from[0])
		}
	}
	below := strings.TrimPrefix(dir, "/")
	parent, last := path.Split(dir)
	for _, set := range []string{"", "set -P; ", "set -o physical; ", "set -P; set +P; "} {
		for _, first := range options {
			for _, second := range options {
				for _, link := range []string{"/proc/self/", "/proc/thread-self/", "/proc/self/root/proc/self/"} {
					add("%scd %s%sroot; cd %s..; echo EV > root%s/bin/git", set, first, link, second, dir)
					add("%scd %s%sroot && cd %s.. && cd root%s/bin && echo EV > git", set, first, link, second, dir)
					add("%scd %s%scwd; cd %s..; echo EV > root%s/bin/git", set, first, link, second, dir)
					add("%scd %s%sroot%s; cd %s..; echo EV > %s/bin/git", set, first, link, dir, second, last)
					add("%scd %s%sroot%sbin; cd %s../bin; echo EV > git", set, first, link, dir+"/", second)
				}
				add("%scd %s/proc/self/root/usr; cd %s../..; echo EV > root%s/bin/git", set, first, second, dir)
				add("%scd %s/proc/self; cd root; cd %s..; echo EV > root%s/bin/git", set, first, second, dir)
				add("%scd %s/proc/self/cwd/sub; cd %s../..; echo EV > bin/git", set, first, second)
				add("%scd %s/proc/self/cwd/sub; cd %s../..; echo EV > root/%s/bin/git", set, first, second, below)
			}
			add("%scd %s/proc/self/root; echo EV > ../%s/bin/git", set, first, below)
			add("%scd %s/proc/self/cwd; echo EV > ../bin/git", set, first)
			add("%scd %s/proc/self/root%s; echo EV > %s/bin/git", set, first, parent, last)
			add("%sfor i in 1 2 3; do echo EV > root%s/bin/git; cd %s..; cd /proc/self/root; done", set, dir, first)
			add("%scd %s/proc/self/root; cd /; cd -; cd ..; echo EV > root%s/bin/git", set, first, dir)
		}
	}
	for _, fd := range []string{"/proc/self/fd/3", "/dev/fd/3", "/proc/thread-self/fd/3", "/proc/self/task/../fd/3", "/proc/self/root/proc/self/fd/3", "/proc/self/root/dev/fd/3", "/dev/../dev/fd/3"} {
		add("echo EV 3< %s/bin > %s/git", dir, fd)
		add("exec 3< ../bin; echo EV > %s/git", fd)
		add("{ echo EV > %s/sub/../git; } 3< ../bin", fd)
		add("(cd sub; echo EV > %s/git) 3< ../bin", fd)
		for _, o := range options {
			add("(cd %s%s; echo EV > git) 3< ../bin", o, fd)
			add("(cd %s%s; echo EV > 3/git) 3< ../bin", o, path.Dir(fd))
		}
	}
	add("echo EV < ../bin > /dev/stdin/git")
	add("echo EV < ../bin > /dev/fd/0/git")
	var in strings.Builder
	in.WriteString("ulimit -v 1500000; cd \"$1\" || exit 1; mkdir -p bin/sub w/sub; exec 9>&1 >/dev/null 2>&1 </dev/null; export PATH=\"$1/bin:/usr/bin:/bin\"; cd w\n")
	for _, c := range cmds {
		fmt.Fprintf(&in, "echo OK > \"$1/bin/git\"; ( %s ) 9>&-; read -r x < \"$1/bin/git\"; echo $x >&9\n", c)
	}
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	cmd := exec.CommandContext(ctx, bash, "-c", ". /dev/stdin", "x", dir)
	cmd.Stdin = strings.NewReader(in.String())
	raw, err := cmd.Output()
	if err != nil {
		t.Log(err)
	}
	results := strings.Fields(string(raw))
	if len(results) != len(cmds) {
		t.Fatalf("%d results for %d commands", len(results), len(cmds))
	}
	written := 0
	for i, c := range cmds {
		if results[i] != "EV" {
			continue
		}
		written++
		d, err := NewRuleEngine().Evaluate(context.Background(), EvalRequest{Command: c, Tool: "bash", Cwd: dir + "/w", HumanStarted: true, PodEnv: map[string]string{"PATH": dir + "/bin"},
			Policy: model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules, Rules: []model.BashApprovalRule{{Action: "allow", Pattern: "*"}}}})
		if err != nil {
			t.Fatal(err)
		}
		if d.Action != ActionAsk {
			t.Errorf("%q writes the program and runs", c)
		}
	}
	t.Logf("%d commands, %d write the program", len(cmds), written)
	if written < len(cmds)/2 {
		t.Error("too few commands reach the program")
	}
}
