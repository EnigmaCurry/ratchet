package transcribe

import (
	"context"
	"fmt"
	"net/http"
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

// An ssh that fails at once has its message in the very first error, every time:
// from the connection, and through the HTTP client, whose Write can fail first.
func TestSSHFailureCarriesStderr(t *testing.T) {
	fakeSSH(t, "echo 'Permission denied (stand-in)' >&2; exit 255")
	const want = "transcribe ssh: Permission denied (stand-in)"
	const runs = 200

	lost := map[string]int{}
	for range runs {
		conn, err := sshSTTDialer("host.invalid", "8091")(context.Background(), "tcp", "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = conn.Read(make([]byte, 64)); err == nil || !strings.Contains(err.Error(), want) {
			lost[fmt.Sprint(err)]++
		}
		_ = conn.Close()
	}
	if len(lost) > 0 {
		t.Errorf("Read: of %d errors, these lack %q: %v", runs, want, lost)
	}

	httpc := &http.Client{Transport: newSSHTransport("host.invalid", "8091")}
	lost = map[string]int{}
	for range runs {
		resp, err := httpc.Post("http://stand-in/x", "text/plain", strings.NewReader("body"))
		if err == nil {
			resp.Body.Close()
			t.Fatal("request succeeded")
		}
		if !strings.Contains(err.Error(), want) {
			lost[err.Error()]++
		}
	}
	if len(lost) > 0 {
		t.Errorf("HTTP: of %d errors, these lack %q: %v", runs, want, lost)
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
