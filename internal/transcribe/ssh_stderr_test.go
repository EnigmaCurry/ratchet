package transcribe

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeSSH puts a stand-in ssh, a shell script with the given body, first on PATH.
func fakeSSH(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// An ssh that exits at once has its stderr read while os/exec may still be
// copying it: run with -race.
func TestSSHConnReadsStderrOfExitedChild(t *testing.T) {
	fakeSSH(t, "echo 'no route to stand-in' >&2; exit 255")
	conn, err := sshSTTDialer("host.invalid", "8091")(context.Background(), "tcp", "")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// stdout can reach EOF before the text has been copied, so read again until
	// it is there.
	const want = "transcribe ssh: no route to stand-in"
	buf := make([]byte, 64)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		n, err := conn.Read(buf)
		if err == nil || n != 0 {
			t.Fatalf("Read = %d, %v; want an error", n, err)
		}
		if strings.Contains(err.Error(), want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Read error = %v, want it to contain %q", err, want)
		}
	}
}

// A grandchild that keeps stderr open (as an ssh ControlPersist master does)
// must not hold up Close.
func TestSSHConnCloseDoesNotWaitForGrandchild(t *testing.T) {
	fakeSSH(t, "sleep 3 >/dev/null & echo started; exec cat")
	conn, err := sshSTTDialer("host.invalid", "8091")(context.Background(), "tcp", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Read(make([]byte, 64)); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_ = conn.Close()
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("Close took %v", d)
	}
}
