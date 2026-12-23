//go:build linux

package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"unsafe"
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
