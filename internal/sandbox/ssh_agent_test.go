package sandbox

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestPodSSHAgentWiring checks that every container names the Pod's ssh-agent
// in its environment, that Stage B starts it, and that bot shell calls and
// terminal starts carry SSH_AUTH_SOCK and start it on demand (an agent that
// died, or a container created before it existed).
func TestPodSSHAgentWiring(t *testing.T) {
	// No single quotes, so the script embeds in single-quoted shell words.
	if strings.ContainsRune(sshAgentScript, '\'') {
		t.Fatalf("sshAgentScript has a single quote: %s", sshAgentScript)
	}
	m, f := newTestManager(t, "", nil)
	f.commandHandler = func(slug, cmd string) (string, int, time.Duration) { return "", 0, 0 }
	ctx := context.Background()
	pod := testPod("agent")
	if _, err := m.RunBash(ctx, model.BashRequest{Pod: pod, Command: "ssh-add -l", WaitSeconds: 5}); err != nil {
		t.Fatalf("RunBash: %v", err)
	}
	if _, _, err := m.ServePodTerminal(ctx, pod, true, "", 24, 80, strings.NewReader(""), io.Discard, nil); err != nil {
		t.Fatalf("ServePodTerminal: %v", err)
	}

	f.mu.Lock()
	c := f.containers["ratchet-pod-agent"]
	f.mu.Unlock()
	if c == nil {
		t.Fatal("pod container not created")
	}
	if !containsEnv(c.env, "SSH_AUTH_SOCK=/tmp/ratchet-ssh-agent/agent.sock") {
		t.Errorf("container env lacks SSH_AUTH_SOCK: %v", c.env)
	}

	var stageB, bash, term bool
	for _, ex := range snapshotExecs(f) {
		if len(ex.Cmd) < 3 {
			continue
		}
		script := ex.Cmd[len(ex.Cmd)-1]
		switch {
		case strings.Contains(script, "# ratchet-bootstrap-setup") && ex.Cmd[0] == "/usr/bin/env":
			stageB = true
			if ex.User != sandboxUserSpec {
				t.Errorf("Stage B user = %q", ex.User)
			}
			if !strings.Contains(script, sshAgentScript) {
				t.Errorf("Stage B does not start the ssh-agent: %s", script)
			}
		case ex.Cmd[0] == "bash" && strings.Contains(script, "RATCHET_CMD"):
			bash = true
			if !strings.HasPrefix(script, sshAgentScript+"; setsid=") {
				t.Errorf("RunBash wrapper does not start the ssh-agent first: %s", script)
			}
			if len(ex.Env) == 0 || ex.Env[0] != sshAgentEnv {
				t.Errorf("RunBash env should start with %s (so pod/bot env can override): %v", sshAgentEnv, ex.Env)
			}
		case ex.Cmd[0] == "/bin/sh" && strings.Contains(script, "attach-session"):
			term = true
			if !strings.HasPrefix(script, sshAgentScript+"; ") {
				t.Errorf("terminal script does not start the ssh-agent first: %s", script)
			}
			if !containsEnv(ex.Env, sshAgentEnv) {
				t.Errorf("terminal env lacks %s: %v", sshAgentEnv, ex.Env)
			}
		}
	}
	if !stageB || !bash || !term {
		t.Fatalf("execs seen: stageB=%v bash=%v terminal=%v", stageB, bash, term)
	}
}

// TestPodSSHAgentEnvOverridable checks a Pod env SSH_AUTH_SOCK comes after the
// default in the container environment, so it wins.
func TestPodSSHAgentEnvOverridable(t *testing.T) {
	pod := testPod("x")
	pod.Env = map[string]string{"SSH_AUTH_SOCK": "/elsewhere"}
	env := containerEnv(pod)
	def, own := -1, -1
	for i, e := range env {
		switch e {
		case sshAgentEnv:
			def = i
		case "SSH_AUTH_SOCK=/elsewhere":
			own = i
		}
	}
	if def < 0 || own < def {
		t.Fatalf("default at %d, pod's at %d: %v", def, own, env)
	}
}

// The Pod's own agent, by its exact command line, is plumbing like the
// init/idle anchors; any other ssh-agent is the user's work.
func TestPodSSHAgentIsSystemAnchor(t *testing.T) {
	for _, tc := range []struct {
		cmd  string
		want bool
	}{
		{"ssh-agent -a /tmp/ratchet-ssh-agent/agent.sock", true},
		{"/usr/bin/ssh-agent -a /tmp/ratchet-ssh-agent/agent.sock", true},
		{"ssh-agent", false},
		{"ssh-agent -s", false},
		{"ssh-agent -a /tmp/other.sock", false},
		{"ssh-agent -D -a /tmp/ratchet-ssh-agent/agent.sock", false},
		{"ssh-agent -a /tmp/ratchet-ssh-agent/agent.sock -t 60", false},
		{"bash -c ssh-agent -a /tmp/ratchet-ssh-agent/agent.sock", false},
	} {
		if got := isSystemAnchorProc(4242, tc.cmd); got != tc.want {
			t.Errorf("isSystemAnchorProc(%q) = %v, want %v", tc.cmd, got, tc.want)
		}
	}
	top := &ContainerTopResponse{
		Titles: []string{"UID", "PID", "CMD"},
		Processes: [][]string{
			{"root", "1", "/sbin/docker-init -- sleep infinity"},
			{"1000", "7", "sleep infinity"},
			{"1000", "13", "ssh-agent -a /tmp/ratchet-ssh-agent/agent.sock"},
		},
	}
	if n := countUserProcs(top); n != 0 {
		t.Errorf("countUserProcs with only the Pod's agent = %d, want 0", n)
	}
	if ps := userProcesses(top); len(ps) != 0 {
		t.Errorf("userProcesses with only the Pod's agent = %v, want none", ps)
	}
	top.Processes = append(top.Processes, []string{"1000", "20", "ssh-agent -s"})
	if n := countUserProcs(top); n != 1 {
		t.Errorf("countUserProcs with a user ssh-agent = %d, want 1", n)
	}
	if s := killPodPIDScript(13, "TERM"); !strings.Contains(s, `"ssh-agent -a `+podSSHAgentSock+`"`) {
		t.Errorf("KillPodPID's guard does not protect the Pod's agent: %s", s)
	}
}

// The Pod's agent never keeps a Pod awake: the reaper idles and reaps it.
func TestReaperIgnoresPodSSHAgent(t *testing.T) {
	m, f := newTestManager(t, "", func(cfg *config.Config) { cfg.DefaultIdleReapS = 0 })
	pod := testPod("agentidle")
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}
	f.mu.Lock()
	c := f.containers["ratchet-pod-agentidle"]
	c.procs = append(c.procs, &fakeProc{pid: 13, cmd: "ssh-agent -a " + podSSHAgentSock, running: true})
	f.mu.Unlock()

	st, err := m.PodStatus(ctx, pod)
	if err != nil {
		t.Fatalf("PodStatus: %v", err)
	}
	if st.UserProcs != 0 {
		t.Fatalf("PodStatus UserProcs = %d, want 0", st.UserProcs)
	}
	m.reapPass(ctx)
	m.reapPass(ctx)
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	cid := ps.containerID
	ps.mu.Unlock()
	if cid != "" {
		t.Fatal("a Pod whose only process is its ssh-agent should be reaped")
	}
}

// A user-started ssh-agent is user work and holds the Pod awake.
func TestReaperHoldsWithUserSSHAgent(t *testing.T) {
	m, f := newTestManager(t, "", func(cfg *config.Config) { cfg.DefaultIdleReapS = 0 })
	pod := testPod("useragent")
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}
	f.mu.Lock()
	c := f.containers["ratchet-pod-useragent"]
	c.procs = append(c.procs,
		&fakeProc{pid: 13, cmd: "ssh-agent -a " + podSSHAgentSock, running: true},
		&fakeProc{pid: 20, cmd: "ssh-agent -a /tmp/mine.sock", running: true})
	f.mu.Unlock()
	m.reapPass(ctx)
	m.reapPass(ctx)
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	cid := ps.containerID
	ps.mu.Unlock()
	if cid == "" {
		t.Fatal("a user-started ssh-agent should hold the Pod awake")
	}
}
