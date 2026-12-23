package sshconn

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// dial connects to a stand-in ssh, a shell script with the given body.
func dial(t *testing.T, body string) net.Conn {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	c, err := Dial(context.Background(), "test", "stand-in", "host.invalid")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// readErr returns the error of one Read that must fail, and how long it took.
func readErr(t *testing.T, c net.Conn) (error, time.Duration) {
	t.Helper()
	start := time.Now()
	n, err := c.Read(make([]byte, 64))
	if n != 0 || err == nil {
		t.Fatalf("Read = %d, %v; want an error", n, err)
	}
	return err, time.Since(start)
}

func TestWriteFailureCarriesStderr(t *testing.T) {
	const want = "test ssh: Permission denied (stand-in) ("
	for i := range 200 {
		c := dial(t, "exec <&-; echo 'Permission denied (stand-in)' >&2; exit 255")
		var err error
		for err == nil { // until ssh has closed its stdin
			_, err = c.Write([]byte("x"))
		}
		if !strings.HasPrefix(err.Error(), want) {
			t.Fatalf("run %d: Write error = %v, want it to start with %q", i, err, want)
		}
		_ = c.Close()
	}
}

// While ssh works, nothing waits for stderr, which stays open all along, nor
// does the normal end of a stream.
func TestSuccessPathDoesNotWait(t *testing.T) {
	c := dial(t, "cat; exec >&-; exec sleep 5")
	buf := make([]byte, 4)
	start := time.Now()
	for range 200 {
		if _, err := c.Write([]byte("ping")); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(c, buf); err != nil {
			t.Fatal(err)
		}
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("200 round trips took %v", d)
	}
	if err := c.(*conn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if err, d := readErr(t, c); err != io.EOF || d >= stderrWait {
		t.Errorf("end of stream: %v after %v, want a bare EOF at once", err, d)
	}
	// The wait would have used this up.
	waited := true
	c.(*conn).settleOnce.Do(func() { waited = false })
	if waited {
		t.Error("the success path waited for stderr")
	}
}

// An ssh that neither exits nor closes stderr holds a caller up for stderrWait,
// once.
func TestWaitIsBounded(t *testing.T) {
	c := dial(t, "echo partial >&2; exec >&-; exec sleep 10")
	err, d := readErr(t, c)
	if d < stderrWait/2 || d > stderrWait+2*time.Second {
		t.Errorf("first Read took %v, want about %v", d, stderrWait)
	}
	if !errors.Is(err, io.EOF) || !strings.HasPrefix(err.Error(), "test ssh: partial (") {
		t.Errorf("first Read: %v", err)
	}
	if _, d := readErr(t, c); d >= stderrWait {
		t.Errorf("second Read took %v, want no second wait", d)
	}
}

// Once ssh has exited, a process it left behind with its stderr open does not
// use up the whole wait.
func TestWaitEndsWhenChildExits(t *testing.T) {
	c := dial(t, "sleep 3 </dev/null >/dev/null & echo refused >&2; exit 255")
	err, d := readErr(t, c)
	if !strings.HasPrefix(err.Error(), "test ssh: refused (") {
		t.Errorf("Read: %v", err)
	}
	if d >= stderrWait {
		t.Errorf("Read took %v, want about %v", d, drainWait)
	}
}

// Closing the connection releases a Read that is waiting for stderr.
func TestCloseEndsWait(t *testing.T) {
	c := dial(t, "exec >&-; exec sleep 10")
	time.AfterFunc(50*time.Millisecond, func() { _ = c.Close() })
	if _, d := readErr(t, c); d >= stderrWait {
		t.Errorf("Read took %v after Close", d)
	}
}

func TestErrorTextIsTrimmedAndCapped(t *testing.T) {
	c := dial(t, `i=0; while [ $i -lt 2000 ]; do echo "ééé line $i"; i=$((i+1)); done >&2; printf 'the reason\r\n\n' >&2; exit 255`)
	err, _ := readErr(t, c)
	msg := err.Error()
	if !strings.HasPrefix(msg, "test ssh: ...") || !strings.HasSuffix(msg, "the reason (EOF)") {
		t.Errorf("error = %q", msg)
	}
	if max := maxStderrText + len("test ssh: ... (EOF)"); len(msg) > max {
		t.Errorf("error is %d bytes, want at most %d", len(msg), max)
	}
	if !errors.Is(err, io.EOF) {
		t.Error("the cause is lost")
	}
	if n := len(c.(*conn).stderr.String()); n > maxStderrKept {
		t.Errorf("%d bytes of stderr kept, want at most %d", n, maxStderrKept)
	}
}

func TestDialCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Dial(ctx, "test", "stand-in"); !errors.Is(err, context.Canceled) {
		t.Errorf("Dial = %v", err)
	}
}
