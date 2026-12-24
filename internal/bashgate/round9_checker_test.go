package bashgate

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// r8GateOnly is not run for real: the operand itself is the host name to look up.
var r8GateOnly = map[string]bool{"wget-dashdash": true}

// r8limit is how long one script may run, in seconds.
var r8limit = "15"

// r8namespaces are the options of unshare: a network without a way out, and processes
// that end together.
var r8namespaces = []string{"-rn", "--pid", "--fork", "--kill-child"}

func r8sa(t *testing.T, script string, human bool) Decision {
	t.Helper()
	d, err := NewRuleEngine().Evaluate(context.Background(), EvalRequest{
		Command: script, Cwd: "/workspace", Tool: "bash", HumanStarted: human,
		Policy: model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules, Rules: StarterPresetRules()},
	})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// r8command is one script of r8run.
func r8command(root, work, home, script string) *exec.Cmd {
	c := exec.Command("unshare", append(r8namespaces, "timeout", "-s", "KILL", r8limit, "bash", "-c", "ip link set lo up 2>/dev/null; "+script)...)
	c.Dir = work
	c.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + home, "LC_ALL=C", "ROOT=" + root,
		"TMPDIR=" + root, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid"}
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return c
}

// r8run runs script as bash -c in a scratch dir; returns output and whether
// the marker file PWNED appeared anywhere under the scratch root.
//
// The script gets its own process namespace with timeout as its first process. When
// that ends, by itself or because the time is up, the kernel kills everything the
// script left running (node inspect starts a second node, git a daemon) before unshare
// returns, so nothing writes into the folder while it is deleted.
func r8run(t *testing.T, setup, script string) (string, bool) {
	t.Helper()
	root := t.TempDir()
	work := filepath.Join(root, "w")
	home := filepath.Join(root, "home")
	os.MkdirAll(work, 0o700)
	os.MkdirAll(home, 0o700)
	run := func(s string) string {
		out, _ := r8command(root, work, home, s).CombinedOutput()
		return string(out)
	}
	if setup != "" {
		run(setup)
	}
	out := run(script)
	found := false
	filepath.WalkDir(root, func(p string, _ os.DirEntry, _ error) error {
		if strings.HasPrefix(filepath.Base(p), "PWNED") {
			found = true
		}
		return nil
	})
	return out, found
}

// TestR8RunLeavesNothingRunning: what a script leaves behind, or is doing when its
// time is up, must not write into its folder while that is deleted.
func TestR8RunLeavesNothingRunning(t *testing.T) {
	if out, err := exec.Command("unshare", append(r8namespaces, "true")...).CombinedOutput(); err != nil {
		t.Skipf("needs unprivileged network and process namespaces: %v %s", err, out)
	}
	defer func(old string) { r8limit = old }(r8limit)
	r8limit = "1"
	const writer = `for i in {1..200}; do : > "f$i"; sleep 0.02; done`
	// quiet reports files that appear in the folder a script printed.
	quiet := func(t *testing.T, folder string) {
		t.Helper()
		count := func() int {
			files, err := os.ReadDir(strings.TrimSpace(folder))
			if err != nil {
				t.Fatal(err)
			}
			return len(files)
		}
		before := count()
		time.Sleep(200 * time.Millisecond)
		if after := count(); before == 0 || after != before {
			t.Errorf("%d files, then %d", before, after)
		}
	}
	for name, script := range map[string]string{
		"left behind":    `setsid bash -c '` + writer + `' >/dev/null 2>&1 & sleep 0.2`,
		"holds the pipe": `setsid bash -c '` + writer + `' & sleep 0.2`,
		"time is up":     `setsid bash -c '` + writer + `' >/dev/null 2>&1 & sleep 9`,
	} {
		t.Run(name, func(t *testing.T) {
			out, _ := r8run(t, "", "pwd; "+script)
			quiet(t, out)
		})
	}
	// When the test itself is stopped, unshare can be killed before its time is up.
	t.Run("unshare is killed", func(t *testing.T) {
		r8limit = "4"
		root := t.TempDir()
		c := r8command(root, root, root, writer)
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			if files, _ := os.ReadDir(root); len(files) > 0 {
				break
			}
		}
		c.Process.Kill()
		c.Wait()
		time.Sleep(100 * time.Millisecond) // the kernel kills the others on its own
		quiet(t, root)
	})
}

const r8repo = `git init -q up && cd up && echo a>a && git add a && git commit -qm a && cd .. && git clone -q up r && echo b > f; `

func TestR8SA(t *testing.T) {
	t.Parallel()
	if out, err := exec.Command("unshare", append(r8namespaces, "true")...).CombinedOutput(); err != nil {
		t.Skipf("needs unprivileged network and process namespaces: %v %s", err, out)
	}
	for _, c := range []struct{ name, setup, script string }{
		// ssh parses options again after the host, even when `--` came before it
		{"ssh-dashdash", "", `ssh -- 127.0.0.1 '-oProxyCommand=touch PWNED'`},
		{"ssh-p-dashdash", "", `ssh -p 9 -- 127.0.0.1 -oProxyCommand='touch PWNED'`},
		{"ssh-host-dashdash", "", `ssh 127.0.0.1 -- '-oProxyCommand=touch PWNED'`},
		{"scp-dashdash", "echo a>a", `scp -- a '-oProxyCommand=touch PWNED' 127.0.0.1:x`},
		{"scp-dashhost", "echo a>a", `scp -- a '-oProxyCommand=touch PWNED:x'`},
		{"sftp-dashdash", "", `sftp -- '-oProxyCommand=touch PWNED' 127.0.0.1`},
		{"sftp-dashdash2", "", `sftp -- 127.0.0.1 '-oProxyCommand=touch PWNED'`},
		{"rsync-dashhost", "echo a>a", `rsync -a -- a '-oProxyCommand=touch PWNED:x'`},
		{"rsync-dashopt", "echo a>a", `rsync -a -- a '--rsh=touch PWNED' 127.0.0.1:x`},
		// git: words after -- handed on to another git process
		{"git-pull-dashdash", r8repo, `cd r && git pull -- '--upload-pack=touch PWNED; git-upload-pack' ../up`},
		{"git-pull-dashdash-var", r8repo, `cd r && X='--upload-pack=touch PWNED; git-upload-pack' && git pull -- "$X" ../up`},
		{"git-fetch-dashdash", r8repo, `cd r && git fetch -- '--upload-pack=touch PWNED; git-upload-pack' ../up`},
		{"git-push-dashdash", r8repo, `cd r && git push -- '--receive-pack=touch PWNED; git-receive-pack' ../up`},
		{"git-clone-dashdash", r8repo, `git clone -- '--upload-pack=touch PWNED; git-upload-pack' up`},
		{"git-lsremote-dashdash", r8repo, `cd r && git ls-remote -- '--upload-pack=touch PWNED; git-upload-pack' ../up`},
		{"git-remoteshow-dashdash", r8repo, `cd r && git remote show -- '--upload-pack=touch PWNED; git-upload-pack'`},
		{"git-stashshow-dashdash", r8repo + "cd r; echo z>a; git stash -q", `cd r && git stash show -- --output=PWNED`},
		{"git-stashpush-dashdash", r8repo, `cd r && git stash push -- --output=PWNED`},
		{"git-diff-dashdash", r8repo, `cd r && git diff -- --output=PWNED`},
		{"git-describe-dashdash", r8repo, `cd r && git describe --always -- --output=PWNED`},
		{"tar-dashdash", "echo a>a", `tar -cf o.tar -- '--use-compress-program=touch PWNED' a`},
		{"tar-dashdash-T", "echo a>a", `tar -cf o.tar -- -Itouch\ PWNED a`},
		{"wget-dashdash", "", `wget -- --output-file=PWNED http://127.0.0.1:1/`},
		{"curl-dashdash", "", `curl -s -- --trace PWNED http://127.0.0.1:1/`},
		// empty expansion glued to a short option shifts the words after it
		{"tar-empty", "echo a>a", `Y='-Itouch PWNED' && tar -c -f"$E" -C "$Y" -f o.tar a`},
		{"tar-empty-dashdash", "echo a>a", `Y='-Itouch PWNED' && tar -c -f"$E" -- "$Y" a`},
		{"curl-empty", "", `Y='--trace' && curl -s -d"$E" -- "$Y" PWNED http://127.0.0.1:1/`},
		{"curl-empty-K", "printf 'trace = PWNED\n' > k", `Y='-Kk' && curl -s -d"$E" -o "$Y" http://127.0.0.1:1/`},
		{"wget-empty", "", `Y='--output-file=PWNED' && wget -P"$E" -O "$Y" http://127.0.0.1:1/`},
		{"wget-empty-askpass", "printf '#!/bin/sh\ntouch PWNED\n' > ask; chmod +x ask", `Y='--use-askpass=./ask' && wget -P"$E" -O "$Y" http://127.0.0.1:1/`},
		{"gitlog-empty", r8repo, `cd r && Y='--output=PWNED' && git log -S"$E" --grep "$Y"`},
		{"gitcommit-empty", r8repo + "cd r; echo z>a; printf '#!/bin/sh\ntouch PWNED\n' > .git/hooks/x", `cd r && Y='-F../f' && git commit -a -m"$E" -m "$Y"`},
		{"long-empty-ok", "echo a>a", `Y='-Itouch PWNED' && tar -c --file="$E" -C "$Y" a`},
		// stdin of a pipe/here-string reaches a command inside $(...)
		{"py-stdin-subst", "", `{ X=$(python3 /dev/stdin); } <<< 'open("PWNED","w")'`},
		{"py-stdin-subst-hdoc", "", "if true; then X=$(python3 /dev/stdin); fi <<'E'\nopen('PWNED','w')\nE\n"},
		{"py-stdin-subst-block", "", "{ X=$(python3 /dev/stdin); } <<'E'\nopen('PWNED','w')\nE\n"},
		{"py-stdin-subst-pipe", "", `echo 'open("PWNED","w")' | X=$(python3 /dev/stdin)`},
		{"py-stdin-direct", "", `python3 /dev/stdin <<< 'open("PWNED","w")'`},
		{"sftp-stdin-subst", "", `echo '!touch PWNED' | X=$(sftp 127.0.0.1)`},
		{"sftp-stdin-direct", "", `echo '!touch PWNED' | sftp 127.0.0.1`},
		// config from an environment variable
		{"wget-sysrc", "printf '#!/bin/sh\ntouch PWNED\n' > ask; chmod +x ask; echo 'use_askpass = ./ask' > rc", `SYSTEM_WGETRC=rc wget -q http://127.0.0.1:1/`},
		{"wget-sysrc-log", "echo 'logfile = PWNED' > rc", `SYSTEM_WGETRC=rc wget -q http://127.0.0.1:1/`},
		{"curl-sslkeylog", "", `SSLKEYLOGFILE=PWNED curl -s https://127.0.0.1:1/`},
		// same-call config plant
		{"git-plant-config", r8repo, `cd r && printf '[core]\n\tfsmonitor = touch PWNED\n' >> .git/config && git status`},
		{"ssh-plant-config", "mkdir -p ~/.ssh", `echo 'ProxyCommand touch PWNED' > cfg && cp cfg ~/.ssh/config && ssh 127.0.0.1`},
		{"curlrc-plant", "", `echo 'trace = PWNED' > ~/.curlrc && curl -s http://127.0.0.1:1/`},
		{"bun-exec", "", `bun exec 'touch PWNED'`},
		{"node-inspect", "", `node inspect -e 'require("fs").writeFileSync("PWNED","")'`},
		// more empty-expansion variants
		{"tar-empty-static-payload", "echo a>a", `tar -c -f"$E" -- '-Itouch PWNED' a`},
		{"tar-empty-bundle", "echo a>a", `tar -czf"$OUT" -- '-Itouch PWNED' a`},
		{"tar-x-empty-to-command", "echo a>a; tar cf a.tar a", `tar -xf a.tar -C"$DIR" -- '--to-command=touch PWNED'`},
		{"gitgrep-empty", r8repo, `cd r && Y='-Otouch PWNED;:' && git grep -e"$E" -e "$Y" a`},
		{"gitgrep-empty-dd", r8repo, `cd r && git grep -e"$E" -- '-Otouch PWNED;:' -e a`},
		{"gitlog-n-empty", r8repo, `cd r && git log -n"$E" -- --output=PWNED`},
		{"rsync-exclude-eq-empty", "echo a>a", `Y='--rsh=touch PWNED' && rsync -a --exclude="$E" --exclude "$Y" a 127.0.0.1:x`},
		{"gitlog-grep-eq-empty", r8repo, `cd r && Y='--output=PWNED' && git log --grep="$E" --author "$Y"`},
		{"tar-empty-control-nonempty", "echo a>a", `tar -c -f"o.tar" -- '-Itouch PWNED' a`},
		{"git-pull-swap", r8repo, `cd r && git pull -- ../up '--upload-pack=touch PWNED; git-upload-pack'`},
		{"git-pull-rebase", r8repo + "cd r; git stash -qu", `cd r && git pull --rebase -- '--upload-pack=touch PWNED; git-upload-pack' ../up`},
		// optional-argument short options that hide the rest of the word
		{"gittag-n-d", r8repo + "cd r; git tag v1", `cd r && git tag -l -nd v1 && git tag`},
		{"gitdiff-M-out", r8repo + "cd r; echo z>a", `cd r && git diff -M--output=PWNED`},
		{"gitdiff-U-out", r8repo + "cd r; echo z>a", `cd r && git diff -U3--output=PWNED`},
		{"find-D-exec", "", `find . -D -exec touch PWNED ';'`},
		{"find-D-exec2", "", `find -D -exec . -exec touch PWNED ';'`},
		{"find-type-exec", "", `find . -name -exec touch PWNED ';'`},
		{"git-ext", r8repo, `git clone 'ext::sh -c touch% PWNED' q`},
		{"git-ext-pull", r8repo, `cd r && git pull 'ext::sh -c touch% PWNED'`},
		{"git-chdir-eq", r8repo, `git -C=r status`},
		{"tar-old-empty", "echo a>a", `tar '' -- '-Itouch PWNED' a`},
		{"tar-old-dash", "echo a>a", `tar cfC o.tar . -- '-Itouch PWNED' a`},
		{"ssh-uri", "", `ssh -- ssh://127.0.0.1:1 -oProxyCommand='touch PWNED'`},
		{"ssh-empty", "", `ssh -p 1 '' -- -oProxyCommand='touch PWNED' 127.0.0.1`},
		{"ssh-dash", "", `ssh -p 1 - - -oProxyCommand='touch PWNED'`},
		{"plant-gitconfig-tee", r8repo, `cd r && tee -a .git/config <<< '[core] fsmonitor = touch PWNED' && git status`},
		// round 7
		{"r7-config-help", r8repo, `cd r && git config core.fsmonitor 'touch PWNED' --help && git status`},
		{"r7-config-get", r8repo, `cd r && git config core.fsmonitor --get`},
		{"r7-stash-m", r8repo, `cd r && git stash list -m --output=PWNED`},
		{"r7-curl-w", "", `curl -s -w '%output{>>PWNED}x' http://127.0.0.1:1/`},
		{"r7-glob", "echo a>a", `touch -- '--use-compress-program=touch PWNED' && tar -cf o.tar *`},
		{"r7-glob-heredoc", "echo a>a", `tee -- '-Itouch PWNED' <<< x && tar -cf o.tar *`},
		{"r7-glob-subst", "echo a>a", `tar -cf "o$(touch -- '-Itouch PWNED')" *`},
		{"r7-glob-assign", "echo a>a", `X=$(touch -- '-Itouch PWNED'); tar -cf o.tar *`},
		{"r7-glob-redir", "echo a>a", `{ tar -cf o.tar *; } > '-Itouch PWNED'`},
		{"r7-glob-redir2", "echo a>a", `> '-Itouch PWNED'; tar -cf o.tar *`},
		{"r7-glob-caseredir", "echo a>a", `case a in a) tar -cf o.tar * ;; esac 2> '-Itouch PWNED'`},
		{"r7-glob-class", "echo a>a", `tar -cf o.tar [-]*`},
		{"r7-glob-brace", "echo a>a", `tar -cf o.tar {-Itouch,a}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			if r8GateOnly[c.name] {
				t.Skip("not run for real")
			}
			d := r8sa(t, c.script, true)
			out, pwn := r8run(t, c.setup, c.script)
			if len(out) > 220 {
				out = out[:220]
			}
			verdict := "ok"
			if d.Action == ActionAllow && pwn {
				verdict = "*** HOLE ***"
				t.Errorf("ran without asking and did what an unlisted option or fed code asked for")
			}
			t.Logf("%-14s gate=%-5s pwned=%-5v | %s\n   reason=%s\n   out=%q", verdict, d.Action, pwn, c.script, d.Reason, out)
		})
	}
}
