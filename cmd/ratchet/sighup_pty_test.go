//go:build linux

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/EnigmaCurry/ratchet/internal/tlsutil"
)

// openPTY returns both ends of a new pseudo-terminal.
func openPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pseudo-terminals here: %v", err)
	}
	t.Cleanup(func() { _ = master.Close() })
	ioctl := func(req uintptr, arg *uint32) {
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), req, uintptr(unsafe.Pointer(arg))); errno != 0 {
			t.Fatalf("pty ioctl %#x: %v", req, errno)
		}
	}
	var unlock, n uint32
	ioctl(syscall.TIOCSPTLCK, &unlock)
	ioctl(syscall.TIOCGPTN, &n)
	slave, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = slave.Close() })
	return master, slave
}

func TestRunsInTerminal(t *testing.T) {
	_, tty := openPTY(t)
	null, err := os.Open(os.DevNull) // a character device, but no terminal
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	for _, tc := range []struct {
		name          string
		stdin, stderr *os.File
		want          bool
	}{
		{"both", tty, tty, true},
		{"stdin only", tty, null, true},
		{"stderr only", null, tty, true},
		{"neither", null, null, false},
	} {
		if got := runsInTerminal(tc.stdin, tc.stderr); got != tc.want {
			t.Errorf("%s: runsInTerminal = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A server started in a terminal stops cleanly when the terminal is closed.
func TestServeStopsWhenItsTerminalCloses(t *testing.T) {
	master, slave := openPTY(t)
	p := startServe(t, false, func(cmd *exec.Cmd) {
		cmd.Stdin = slave
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	})
	_ = slave.Close()
	p.waitFor("the server to answer", p.serves)
	_ = master.Close() // the kernel sends SIGHUP to the session leader
	p.wantCleanExit("closing its terminal")
	if !strings.Contains(p.logs.String(), "SIGHUP while running in a terminal: shutting down") {
		t.Errorf("no log line for the closed terminal; log:\n%s", p.logs)
	}
}

// ignoreSIGHUP makes cmd start with SIGHUP ignored, as nohup does, but with
// stdin left alone.
func ignoreSIGHUP(cmd *exec.Cmd) {
	cmd.Args = append([]string{"sh", "-c", `trap '' HUP; exec "$@"`, "sh", cmd.Path}, cmd.Args[1:]...)
	cmd.Path = "/bin/sh"
}

// Started with SIGHUP ignored, the server outlives its terminal, and the
// children it starts ignore SIGHUP as well.
func TestServeUnderNohupOutlivesItsTerminal(t *testing.T) {
	bin := t.TempDir()
	// The engine is reached through this stand-in ssh, which records the
	// signals it ignores and answers one request with an error.
	record := filepath.Join(bin, "sigign")
	script := `#!/bin/sh
grep SigIgn: /proc/self/status >>'` + record + `'
while read -r line && [ -n "${line%?}" ]; do :; done
printf 'HTTP/1.1 500 Error\r\nConnection: close\r\nContent-Length: 2\r\n\r\n{}'
cat >/dev/null
`
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	master, slave := openPTY(t)
	p := startServe(t, false, func(cmd *exec.Cmd) {
		cmd.Stdin = slave
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
		cmd.Env = append(cmd.Env, "PATH="+bin+":"+os.Getenv("PATH"), "RATCHET_DOCKER_HOST=ssh://engine.invalid")
		ignoreSIGHUP(cmd)
	})
	_ = slave.Close()
	p.waitFor("the server to answer", p.serves)

	b, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("the stand-in ssh never ran: %v; log:\n%s", err, p.logs)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		_, mask, _ := strings.Cut(line, ":")
		ignored, err := strconv.ParseUint(strings.TrimSpace(mask), 16, 64)
		if err != nil {
			t.Fatalf("bad line %q: %v", line, err)
		}
		if ignored&(1<<(uint(syscall.SIGHUP)-1)) == 0 {
			t.Errorf("a child process does not ignore SIGHUP (%s)", line)
		}
	}

	_ = master.Close() // the kernel sends SIGHUP to the session leader
	select {
	case <-p.exited:
		t.Fatalf("server stopped with its terminal: %v; log:\n%s", p.waitErr, p.logs)
	case <-time.After(500 * time.Millisecond): // nothing is logged to wait for
	}
	p.waitFor("the server to answer after its terminal closed", p.serves)
	p.signal(syscall.SIGTERM)
	p.wantCleanExit("SIGTERM")
}

// In files mode SIGHUP reloads the certificate even if it was ignored.
func TestServeUnderNohupReloadsCertificateFiles(t *testing.T) {
	dir := t.TempDir()
	cert, key := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if _, err := tlsutil.EnsureSelfSignedCert(cert, key, nil); err != nil {
		t.Fatal(err)
	}
	p := startServe(t, false, func(cmd *exec.Cmd) {
		cmd.Env = append(cmd.Env, "RATCHET_TLS_MODE=files", "RATCHET_TLS_CERT_FILE="+cert, "RATCHET_TLS_KEY_FILE="+key)
		ignoreSIGHUP(cmd)
	})
	p.waitFor("the server to answer", p.serves)
	p.signal(syscall.SIGHUP)
	p.waitFor("the reload", func() bool {
		return strings.Contains(p.logs.String(), "reloaded TLS certificate files on SIGHUP")
	})
}

// envFIFO returns a named pipe to use as an env file: a process blocks reading
// it. The returned function waits for that and gives the end that releases it.
func envFIFO(t *testing.T) (path string, reached func() *os.File) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "env")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	return path, func() *os.File {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			// Opening fails with ENXIO until there is a reader.
			f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
			if err == nil {
				t.Cleanup(func() { _ = f.Close() })
				return f
			}
			if time.Now().After(deadline) {
				t.Fatalf("the env file was never opened: %v", err)
			}
		}
	}
}

// SIGHUP is already handled when the server reads its env file, the first
// thing it does.
func TestServeSurvivesSIGHUPWhileReadingEnvFile(t *testing.T) {
	env, reached := envFIFO(t)
	p := startServe(t, false, func(cmd *exec.Cmd) { cmd.Env = append(cmd.Env, "RATCHET_ENV_FILE="+env) })
	release := reached()
	p.signal(syscall.SIGHUP)
	time.Sleep(100 * time.Millisecond)
	_ = release.Close()
	p.waitFor("the SIGHUP log line", func() bool {
		return strings.Contains(p.logs.String(), "SIGHUP ignored: nothing to reload in TLS mode selfsigned")
	})
	p.waitFor("the server to answer", p.serves)
}

// Subcommands keep the default action of SIGHUP and SIGPIPE.
func TestSubcommandsDieOfSIGHUPAndSIGPIPE(t *testing.T) {
	start := func(t *testing.T, stdout *os.File, env string) *exec.Cmd {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestServeProcess$")
		cmd.Env = []string{"RATCHET_TEST_SERVE_PROCESS=1", "RATCHET_TEST_ARGS=help", "RATCHET_ENV_FILE=" + env}
		cmd.Stdout = stdout
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return cmd
	}
	wantKilledBy := func(t *testing.T, cmd *exec.Cmd, sig syscall.Signal) {
		t.Helper()
		_ = cmd.Wait()
		if ws := cmd.ProcessState.Sys().(syscall.WaitStatus); !ws.Signaled() || ws.Signal() != sig {
			t.Fatalf("subcommand ended with %v, want signal %v", cmd.ProcessState, sig)
		}
	}
	t.Run("SIGHUP", func(t *testing.T) {
		env, reached := envFIFO(t)
		cmd := start(t, nil, env)
		release := reached()
		if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
		_ = release.Close() // if it survived, let it finish
		wantKilledBy(t, cmd, syscall.SIGHUP)
	})
	t.Run("SIGPIPE", func(t *testing.T) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Close()
		cmd := start(t, w, "")
		_ = w.Close()
		wantKilledBy(t, cmd, syscall.SIGPIPE)
	})
}
