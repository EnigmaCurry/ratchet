package tts

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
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
	const want = "tts ssh: Permission denied (stand-in)"
	const runs = 200

	lost := map[string]int{}
	for range runs {
		conn, err := sshTTSDialer("host.invalid", "8091")(context.Background(), "tcp", "")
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
	conn, err := sshTTSDialer("host.invalid", "8091")(context.Background(), "tcp", "")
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

// TestSSHArguments: the address is ssh's destination, and never an option. One that could be
// one starts no ssh.
func TestSSHArguments(t *testing.T) {
	log := filepath.Join(t.TempDir(), "log")
	fakeSSH(t, `printf '[%s]' "$@" >> `+log+`; exit 255`)
	const before = "[-o][BatchMode=yes][-o][ConnectTimeout=15][-T][-W]"
	for address, want := range map[string]string{ // with DEFAULT for each client's own port
		"ssh://me@host:9/v1":               before + "[127.0.0.1:9][--][me@host]",
		"ssh://host":                       before + "[127.0.0.1:DEFAULT][--][host]",
		"ssh://me@[::1]/v1":                before + "[127.0.0.1:DEFAULT][--][me@::1]",
		"ssh://-oProxyCommand=x@host:9/v1": "", "ssh://-Ffile": "", "ssh://me@-Ffile/v1": "", "ssh://ho st": "", "ssh://": "", "ssh://host:-L1": "", "ssh:///v1": "",
	} {
		phonon, caramel := NewClient(address, "", "", nil), NewCaramelClient(CaramelOptions{BaseURL: address}, nil)
		for port, c := range map[string]struct {
			httpc *http.Client
			err   error // that all its requests give
		}{"8892": {phonon.httpc, phonon.sshErr}, "63983": {caramel.httpc, caramel.sshErr}} {
			if (c.err != nil) != (want == "") {
				t.Errorf("%q, port %s: %v", address, port, c.err)
			}
			_ = os.Remove(log)
			if c.err == nil {
				if resp, err := c.httpc.Get("http://stand-in/"); err == nil {
					resp.Body.Close()
				}
			}
			got, _ := os.ReadFile(log)
			if want := strings.Replace(want, "DEFAULT", port, 1); string(got) != want {
				t.Errorf("%q: ssh started with %q, want %q", address, got, want)
			}
		}
		if want == "" {
			say := model.SpeechRequest{Text: "hi", Voice: "v"}
			if phonon.StreamSpeech(t.Context(), say, io.Discard) == nil || caramel.StreamSpeech(t.Context(), say, io.Discard) == nil {
				t.Errorf("%q: no error for speech", address)
			}
		}
	}
}
