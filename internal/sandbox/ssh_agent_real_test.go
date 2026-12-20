package sandbox

import (
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Real checks of sshAgentScript in a throwaway Debian trixie container (the
// sandbox image's base) running as 1000:1000 with SSH_AUTH_SOCK set as
// containerEnv sets it, each step a separate exec as bot shell calls are.
// Skipped under -short, without podman or docker, or when the image cannot be
// prepared (no network).

const sshAgentTestImage = "localhost/ratchet-sshagenttest:trixie"

func newSSHAgentBox(t *testing.T) *tmuxBox {
	t.Helper()
	if testing.Short() {
		t.Skip("real ssh-agent test skipped with -short")
	}
	rt := containerRuntime()
	if rt == "" {
		t.Skip("neither podman nor docker is available")
	}
	if exec.Command(rt, "image", "inspect", sshAgentTestImage).Run() != nil {
		name := "ratchet-sshagenttest-build-" + strconv.FormatInt(time.Now().UnixNano(), 36)
		out, err := exec.Command(rt, "run", "--name", name, "docker.io/library/debian:trixie-slim",
			"sh", "-c", "apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends openssh-client >/dev/null").CombinedOutput()
		if err != nil {
			_ = exec.Command(rt, "rm", "-f", name).Run()
			t.Skipf("cannot prepare debian:trixie-slim with openssh-client (%v): %s", err, lastLines(out, 5))
		}
		out, err = exec.Command(rt, "commit", name, sshAgentTestImage).CombinedOutput()
		_ = exec.Command(rt, "rm", "-f", name).Run()
		if err != nil {
			t.Skipf("cannot commit ssh-agent test image (%v): %s", err, lastLines(out, 5))
		}
	}
	name := "ratchet-sshagenttest-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	if out, err := exec.Command(rt, "run", "-d", "--rm", "--init", "--name", name, "--user", sandboxUserSpec,
		"-e", sshAgentEnv, sshAgentTestImage, "sleep", "infinity").CombinedOutput(); err != nil {
		t.Fatalf("%s run: %v: %s", rt, err, out)
	}
	t.Cleanup(func() { _ = exec.Command(rt, "rm", "-f", "-t", "0", name).Run() })
	return &tmuxBox{t: t, rt: rt, ctr: name}
}

// agents counts ssh-agent processes in the container.
func agents(b *tmuxBox) int {
	b.t.Helper()
	n, err := strconv.Atoi(b.mustSh(`n=0; for f in /proc/[0-9]*/comm; do [ "$(cat "$f" 2>/dev/null)" = ssh-agent ] && n=$((n+1)); done; echo $n`))
	if err != nil {
		b.t.Fatal(err)
	}
	return n
}

func TestPodSSHAgentRealPersistsAcrossExecs(t *testing.T) {
	b := newSSHAgentBox(t)

	// Stage B's run (bash), then a bot call adds a key in its own exec.
	b.mustSh(`bash -c '` + sshAgentScript + `'`)
	if n := agents(b); n != 1 {
		t.Fatalf("ssh-agents after bootstrap = %d, want 1", n)
	}
	if st := b.mustSh(`stat -c '%a %u' ` + podSSHAgentDir); st != "700 1000" {
		t.Errorf("agent dir mode/owner = %q, want \"700 1000\"", st)
	}
	fp := b.mustSh(sshAgentScript + `; ssh-keygen -q -t ed25519 -N '' -C ratchet-test -f /tmp/k && ssh-add -q /tmp/k && ssh-keygen -lf /tmp/k.pub | cut -d' ' -f2`)
	if !strings.HasPrefix(fp, "SHA256:") {
		t.Fatalf("fingerprint = %q", fp)
	}

	// A later call, a separate exec, sees the key. Starting again is cheap
	// and does not wait on a lock held by the agent.
	start := time.Now()
	list := b.mustSh(sshAgentScript + `; ssh-add -l`)
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("second start took %v (lock descriptor leaked to the agent?)", d)
	}
	if !strings.Contains(list, fp) {
		t.Fatalf("ssh-add -l in a second exec = %q, want %s", list, fp)
	}
	if n := agents(b); n != 1 {
		t.Fatalf("ssh-agents after second call = %d, want 1", n)
	}

	// Concurrent starters (sh, as the terminal runs it) leave one agent.
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); b.sh(sshAgentScript) }()
	}
	wg.Wait()
	if n := agents(b); n != 1 {
		t.Fatalf("ssh-agents after concurrent starts = %d, want 1", n)
	}

	// An agent that died leaves a stale socket: the next call starts a fresh,
	// empty one on the same path.
	b.mustSh(`kill $(for f in /proc/[0-9]*/comm; do [ "$(cat "$f" 2>/dev/null)" = ssh-agent ] && basename "${f%/comm}"; done); sleep 0.2; test -S ` + podSSHAgentSock + ` || touch ` + podSSHAgentSock)
	out, code := b.sh(sshAgentScript + `; ssh-add -l`)
	if code != 1 {
		t.Fatalf("ssh-add -l after restart: exit %d, want 1 (agent up, no keys): %s", code, out)
	}
	if n := agents(b); n != 1 {
		t.Fatalf("ssh-agents after restart = %d, want 1", n)
	}
}

// A symlinked agent directory is refused, and the script still succeeds.
func TestPodSSHAgentRealRefusesSymlinkDir(t *testing.T) {
	b := newSSHAgentBox(t)
	b.mustSh(`mkdir /tmp/elsewhere && ln -s /tmp/elsewhere ` + podSSHAgentDir)
	b.mustSh(sshAgentScript)
	if n := agents(b); n != 0 {
		t.Fatalf("ssh-agents with a symlinked dir = %d, want 0", n)
	}
	if out := b.mustSh(`ls -A /tmp/elsewhere`); out != "" {
		t.Fatalf("wrote into the symlink target: %q", out)
	}
}

// agentPIDs lists the PIDs of the Pod's own agent (exact command line).
func agentPIDs(b *tmuxBox) []string {
	b.t.Helper()
	out := b.mustSh(`for p in /proc/[0-9]*; do [ "$(tr '\0' ' ' 2>/dev/null < "$p/cmdline")" = "ssh-agent -a ` + podSSHAgentSock + ` " ] && echo "${p#/proc/}"; done; true`)
	return strings.Fields(out)
}

// A stopped (wedged) agent must not hang shell calls: the next call gives up
// on it within the timeout, kills it and starts a working one.
func TestPodSSHAgentRealReplacesWedgedAgent(t *testing.T) {
	b := newSSHAgentBox(t)
	b.mustSh(sshAgentScript)
	old := agentPIDs(b)
	if len(old) != 1 {
		t.Fatalf("agents = %v, want one", old)
	}
	b.mustSh(`kill -STOP ` + old[0])
	start := time.Now()
	out, code := b.sh(sshAgentScript + `; ssh-add -l`)
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("call with a stopped agent took %v", d)
	}
	if code != 1 {
		t.Fatalf("ssh-add -l after replacing a stopped agent: exit %d, want 1: %s", code, out)
	}
	now := agentPIDs(b)
	if len(now) != 1 || now[0] == old[0] {
		t.Fatalf("agents after replace = %v (old %s), want one new", now, old[0])
	}
}

// KillPodPID's in-container guard refuses the Pod's agent and still kills an
// ssh-agent the user started.
func TestPodSSHAgentRealKillGuard(t *testing.T) {
	b := newSSHAgentBox(t)
	b.mustSh(sshAgentScript)
	pids := agentPIDs(b)
	if len(pids) != 1 {
		t.Fatalf("agents = %v, want one", pids)
	}
	pid, _ := strconv.Atoi(pids[0])
	if out, code := b.sh(killPodPIDScript(pid, "TERM")); code == 0 || !strings.Contains(out, "anchor") {
		t.Fatalf("kill guard let the Pod's agent be killed: exit %d: %s", code, out)
	}
	if got := agentPIDs(b); len(got) != 1 || got[0] != pids[0] {
		t.Fatalf("Pod's agent gone after refused kill: %v", got)
	}
	user := b.mustSh(`ssh-agent -a /tmp/mine.sock >/dev/null; sleep 0.2; for p in /proc/[0-9]*; do [ "$(tr '\0' ' ' 2>/dev/null < "$p/cmdline")" = "ssh-agent -a /tmp/mine.sock " ] && echo "${p#/proc/}"; done; true`)
	upid, err := strconv.Atoi(user)
	if err != nil {
		t.Fatalf("user agent pid %q: %v", user, err)
	}
	b.mustSh(killPodPIDScript(upid, "TERM"))
	b.mustSh(`sleep 0.2; grep -qs '^State:.*Z' /proc/` + user + `/status || ! [ -e /proc/` + user + ` ]`)
}
