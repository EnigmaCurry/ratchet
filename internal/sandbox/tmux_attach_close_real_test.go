package sandbox

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// startPrivatePodmanService runs `podman system service` on a socket of its
// own for the test and returns a client for it. It is stopped at cleanup.
func startPrivatePodmanService(t *testing.T) *DockerClient {
	t.Helper()
	if containerRuntime() != "podman" {
		t.Skip("needs podman")
	}
	sock := filepath.Join(t.TempDir(), "podman.sock")
	cmd := exec.Command("podman", "system", "service", "--time=0", "unix://"+sock)
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot start podman system service: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("podman system service socket did not appear")
		}
		time.Sleep(50 * time.Millisecond)
	}
	c, err := NewDockerClient("unix://" + sock)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// attachViewOverAPI attaches a terminal view the way ServePodTerminal does:
// a TTY exec of terminalViewScript as the sandbox user, tagged with
// terminalClientEnv, started with StartExecTTY. It returns a
// func that disconnects the client the way the server does when the
// WebSocket goes (cancel the ctx, close stdin) and waits for StartExecTTY.
func attachViewOverAPI(t *testing.T, b *tmuxBox, c *DockerClient, view, tag string) (disconnect func()) {
	t.Helper()
	return attachViewOverAPIMode(t, b, c, false, view, tag)
}

// attachViewOverAPIMode is attachViewOverAPI with ServePodTerminal's start
// mode: start=true may start the tmux server.
func attachViewOverAPIMode(t *testing.T, b *tmuxBox, c *DockerClient, start bool, view, tag string) (disconnect func()) {
	t.Helper()
	execID, err := c.CreateExec(context.Background(), b.ctr, ExecConfig{
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		Tty:          true,
		User:         sandboxUserSpec,
		Env:          []string{"TERM=xterm-256color", terminalViewEnv + "=" + view, terminalClientEnv + "=" + tag},
		Cmd:          []string{"sh", "-c", podTerminalScript(start, view, 24, 80)},
	})
	if err != nil {
		t.Fatalf("create exec: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stdinR, stdinW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		_, err := c.StartExecTTY(ctx, execID, func() { _ = c.ResizeExec(ctx, execID, 24, 80) }, stdinR, io.Discard)
		done <- err
	}()
	b.waitFor("API client on v-"+view, func() bool {
		return b.tmux(`display-message -p -t '=v-`+view+`:' '#{session_attached}'`) != "0"
	})
	return func() {
		cancel()
		_ = stdinW.Close()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("StartExecTTY did not return after disconnect")
		}
	}
}

// viewClients counts tmux clients attached to v-<view>, and tmux client
// processes for it.
func (b *tmuxBox) viewClients(view string) (attached int, procs int) {
	b.t.Helper()
	out, _ := b.sh(`tmux -S ` + webTermTmuxSocket + ` display-message -p -t '=v-` + view + `:' '#{session_attached}' 2>/dev/null || echo 0`)
	attached, _ = strconv.Atoi(strings.TrimSpace(out))
	ps, _ := b.sh(`for p in /proc/[0-9]*; do tr '\0' ' ' < $p/cmdline 2>/dev/null; echo; done | grep -c '^tmux .*attach-session -t =v-` + view + `' || true`)
	procs, _ = strconv.Atoi(strings.TrimSpace(ps))
	return attached, procs
}

// newSandboxUserTmuxBox is a tmuxBox whose commands run as the sandbox user,
// as the Pod's terminal does (the tmux socket is then the sandbox user's).
func newSandboxUserTmuxBox(t *testing.T) *tmuxBox {
	b := newTmuxBox(t)
	b.mustSh(`chown -R ` + sandboxUserSpec + ` /workspace`)
	b.user = sandboxUserSpec
	return b
}

// waitClientsGone polls until no tmux client is attached to v-<view> and no
// client process for it runs, for up to 10 s.
func (b *tmuxBox) waitClientsGone(view string) (attached, procs int, waited time.Duration) {
	start := time.Now()
	for time.Since(start) < 10*time.Second {
		attached, procs = b.viewClients(view)
		if attached == 0 && procs == 0 {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	return attached, procs, time.Since(start)
}

// TestTerminalViewAPIClientStaysAfterDisconnect records the engine behaviour
// behind backlog #133's R2 on a real Podman: closing the attach connection of
// a TTY exec does not end it, so a tmux client attached through the API as
// ServePodTerminal attaches it stays attached in the container. If this ever
// fails, the engine started hanging up the PTY itself and
// detachTerminalClient is no longer needed.
func TestTerminalViewAPIClientStaysAfterDisconnect(t *testing.T) {
	b := newSandboxUserTmuxBox(t)
	c := startPrivatePodmanService(t)
	b.setup(true, "first", "")

	disconnect := attachViewOverAPI(t, b, c, "first", randomHex(16))
	disconnect()
	time.Sleep(2 * time.Second)
	a, p := b.viewClients("first")
	t.Logf("2 s after the attach connection closed: session_attached=%d client procs=%d", a, p)
	if a != 1 || p != 1 {
		t.Fatalf("session_attached=%d procs=%d, want the client still attached (1, 1)", a, p)
	}
}

// TestTerminalViewAPIClientGoneAfterDisconnect checks backlog #133's R2 fix
// on a real Podman: after the attach connection closes, detachTerminalClient
// detaches exactly that attach's tmux client (found by its tag), keeps the
// view and every other client, and a killed view leaves no client either.
func TestTerminalViewAPIClientGoneAfterDisconnect(t *testing.T) {
	b := newSandboxUserTmuxBox(t)
	c := startPrivatePodmanService(t)
	m := &SandboxManager{docker: c}

	// The first attach starts the tmux server (start mode, tagged). Its tag
	// must reach that tmux client only: not the server's global environment
	// and not the first pane, or a tmux attach run in a pane would carry it
	// and be detached with the first client.
	firstTag := randomHex(16)
	disconnectStarter := attachViewOverAPIMode(t, b, c, true, "starter", firstTag)
	if env := b.tmux(`show-environment -g`); strings.Contains(env, terminalClientEnv) {
		t.Errorf("the tmux server's global environment carries the tag: %q", env)
	}
	panes := b.tmux(`list-panes -a -F '#{pane_pid}'`)
	for _, pid := range strings.Fields(panes) {
		if out, _ := b.sh(`tr '\0' '\n' < /proc/` + pid + `/environ | grep -c '^` + terminalClientEnv + `=' || true`); strings.TrimSpace(out) != "0" {
			t.Errorf("pane process %s carries the tag", pid)
		}
	}
	if a, p := b.viewClients("starter"); a != 1 || p != 1 {
		t.Fatalf("starter client: session_attached=%d procs=%d", a, p)
	}
	disconnectStarter()
	m.detachTerminalClient(b.ctr, firstTag)
	if a, p, _ := b.waitClientsGone("starter"); a != 0 || p != 0 {
		t.Fatalf("starter client still attached after detach: %d, %d", a, p)
	}

	b.setup(false, "first", "")
	b.setup(false, "other", "")

	// Another tile's client, which must survive the first one's detach.
	disconnectOther := attachViewOverAPI(t, b, c, "other", randomHex(16))
	defer disconnectOther()

	// 1. The WebSocket drops (a reload, a lost network): ServePodTerminal
	//    detaches its client; the view lives on.
	tag := randomHex(16)
	disconnect := attachViewOverAPI(t, b, c, "first", tag)
	a, p := b.viewClients("first")
	t.Logf("attached: session_attached=%d client procs=%d", a, p)
	disconnect()
	m.detachTerminalClient(b.ctr, tag)
	a, p, waited := b.waitClientsGone("first")
	t.Logf("after disconnect + detachTerminalClient: session_attached=%d client procs=%d (waited %s)", a, p, waited.Round(time.Millisecond))
	if a != 0 || p != 0 {
		t.Errorf("tmux client still attached to v-first after detachTerminalClient: session_attached=%d procs=%d", a, p)
	}
	if !b.has("=v-first") || !b.has("=main") {
		t.Fatal("detaching the client destroyed v-first or main; they must outlive it")
	}
	if a, p := b.viewClients("other"); a != 1 || p != 1 {
		t.Errorf("v-other's client was touched: session_attached=%d procs=%d, want 1, 1", a, p)
	}

	// A tag that matches no client is a no-op, and so is a bad tag.
	m.detachTerminalClient(b.ctr, randomHex(16))
	m.detachTerminalClient(b.ctr, "not-hex; true")
	if a, p := b.viewClients("other"); a != 1 || p != 1 {
		t.Errorf("an unmatched tag detached v-other's client: session_attached=%d procs=%d", a, p)
	}

	// 2. The tile closes: the server kills the view (KillPodTerminalView's
	//    script) and the WebSocket goes.
	tag = randomHex(16)
	disconnect = attachViewOverAPI(t, b, c, "first", tag)
	b.mustSh(killTerminalViewScript, terminalViewEnv+"=first")
	disconnect()
	m.detachTerminalClient(b.ctr, tag)
	a, p, waited = b.waitClientsGone("first")
	t.Logf("after view kill + disconnect: session_attached=%d client procs=%d (waited %s)", a, p, waited.Round(time.Millisecond))
	if a != 0 || p != 0 {
		t.Errorf("tmux client still running after its view was killed: session_attached=%d procs=%d", a, p)
	}
}
