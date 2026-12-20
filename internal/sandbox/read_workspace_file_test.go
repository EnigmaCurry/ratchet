package sandbox

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// ReadWorkspaceFile's missing-file exit (44, from its own sh script run for
// real here) is a typed not-found, so /workspace/view answers it with a 404
// by the error's type; a failed read is not.
func TestReadWorkspaceFileMissingIsTypedNotFound(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not installed")
	}
	if _, err := os.Stat("/workspace"); err == nil {
		t.Skip("this host has a /workspace; the script would read it")
	}
	m, f := newTestManager(t, "", nil)
	f.shHandler = func(cfg ExecConfig) (string, string, int, bool) {
		if len(cfg.Cmd) < 3 || cfg.Cmd[1] != "-c" || !strings.Contains(cfg.Cmd[2], "head -c") {
			return "", "", 0, false
		}
		out, err := exec.Command(cfg.Cmd[0], cfg.Cmd[1:]...).Output()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return string(out), string(ee.Stderr), ee.ExitCode(), true
		}
		if err != nil {
			return "", err.Error(), 1, true
		}
		return string(out), "", 0, true
	}
	ctx := context.Background()
	pod := testPod("read")
	_, err := m.ReadWorkspaceFile(ctx, pod, "/workspace/no-such-file-104.md", 1024)
	if !errors.Is(err, model.ErrWorkspaceNotFound) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file: err = %v, want ErrWorkspaceNotFound and os.ErrNotExist", err)
	}

	f.shHandler = func(cfg ExecConfig) (string, string, int, bool) {
		if len(cfg.Cmd) < 3 || !strings.Contains(cfg.Cmd[2], "head -c") {
			return "", "", 0, false
		}
		return "", "head: read error: image not found", 1, true
	}
	_, err = m.ReadWorkspaceFile(ctx, pod, "/workspace/a.md", 1024)
	if err == nil || errors.Is(err, model.ErrWorkspaceNotFound) || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed read: err = %v, want an error that is not a not-found", err)
	}
}

// ReadFileBytes's silent `test -f` failure and a listing's missing folder
// (exit 44) are typed not-founds; another failure is not.
func TestReadFileBytesAndListMissingAreTypedNotFound(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	ctx := context.Background()
	pod := testPod("typed")
	readCode, readErr := 1, ""
	f.shHandler = func(cfg ExecConfig) (string, string, int, bool) {
		if len(cfg.Cmd) >= 3 && strings.Contains(cfg.Cmd[2], "test -f") {
			return "", readErr, readCode, true
		}
		return "", "", 0, false
	}
	_, err := m.ReadFileBytes(ctx, pod, "/workspace/missing.png", 64)
	if !errors.Is(err, model.ErrWorkspaceNotFound) || !errors.Is(err, model.ErrNotFound) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadFileBytes, missing: err = %v, want a typed not-found", err)
	}
	readCode, readErr = 2, "head: image not found"
	_, err = m.ReadFileBytes(ctx, pod, "/workspace/a.png", 64)
	if err == nil || errors.Is(err, model.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadFileBytes, failed read: err = %v, want an error that is not a not-found", err)
	}

	f.pythonHandler = func(cfg ExecConfig, _ []byte) (string, string, int) {
		return "", "", 44
	}
	_, err = m.ListWorkspaceDir(ctx, pod, "/workspace/gone")
	if !errors.Is(err, model.ErrWorkspaceNotFound) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ListWorkspaceDir, missing: err = %v, want a typed not-found", err)
	}
}
