package bashgate

import "testing"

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
	if d := judgeAllowed(t, "echo x > /proc/self/root/dev/null", map[string]string{sshVariable: "ssh -F $X"}, nil); d.Action != ActionAsk {
		t.Error("/dev/null under another name is no longer asked for")
	}
	for _, cmd := range []string{"echo x > /proc/self/cwd/a", "echo x > /proc/self/root/workspace/a", "echo x > /proc/self/fd/2", "cd /proc/self/cwd && echo x > a", "cat /proc/self/status > a", "echo x > /proc/self/root/dev/null"} {
		if d := judgeAllowed(t, cmd, nil, nil); d.Action != ActionAllow {
			t.Errorf("%q asks: %s", cmd, d.Reason)
		}
	}
}
