package sandbox

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// isUserFileExec reports whether cfg is a readUserFile exec, of a path
// ending in suffix.
func isUserFileExec(cfg ExecConfig, suffix string) bool {
	return len(cfg.Cmd) == 12 && cfg.Cmd[0] == "/usr/bin/env" && strings.Contains(cfg.Cmd[6], "# ratchet-userfile") && strings.HasSuffix(cfg.Cmd[9], suffix)
}

// TestUserFileReadsKeepTheirContract: the bounded reads keep each caller's
// answers: a missing file reads as empty (read_file, MEMORY.md) or has no
// target (edit_file); a file over the limit is refused with a clear error,
// never truncated; the preview is cut with the file's real size.
func TestUserFileReadsKeepTheirContract(t *testing.T) {
	m, f, pod, _ := bootPodWithJob(t, false)
	ctx := context.Background()
	if got, err := m.ReadFile(ctx, pod, "/workspace/none.txt", 0, 0); err != nil || got != "" {
		t.Fatalf("ReadFile, missing: %q %v", got, err)
	}
	if err := m.EditFile(ctx, pod, "/workspace/none.txt", "a", "b"); err == nil || !strings.Contains(err.Error(), "target not found") {
		t.Fatalf("EditFile, missing: %v", err)
	}
	if got, active, err := m.ReadRawFileIfActive(ctx, pod, "/workspace/bots/x/MEMORY.md"); err != nil || !active || got != "" {
		t.Fatalf("ReadRawFileIfActive, missing: %q %v %v", got, active, err)
	}
	big := strings.Repeat("y", userFileEditMax+1)
	f.setFS("/workspace/big.txt", big)
	var tl *userFileTooLargeError
	if _, err := m.ReadFile(ctx, pod, "/workspace/big.txt", 0, 0); !errors.As(err, &tl) || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("ReadFile, too large: %v", err)
	}
	if err := m.EditFile(ctx, pod, "/workspace/big.txt", "y", "z"); !errors.As(err, &tl) {
		t.Fatalf("EditFile, too large: %v", err)
	}
	f.setFS("/workspace/ok.txt", "a\nb\nc\n")
	if got, err := m.ReadFile(ctx, pod, "/workspace/ok.txt", 2, 2); err != nil || !strings.Contains(got, "b") || strings.Contains(got, "c") {
		t.Fatalf("ReadFile 2..2: %q %v", got, err)
	}
	pv, err := m.ReadWorkspaceFile(ctx, pod, "/workspace/big.txt", 16)
	if err != nil || len(pv.Data) != 16 || pv.TotalSize != int64(len(big)) || !pv.Truncated {
		t.Fatalf("preview: len %d size %d truncated %v, %v", len(pv.Data), pv.TotalSize, pv.Truncated, err)
	}
	if _, err := m.ReadFileBytes(ctx, pod, "/workspace/ok.txt", 3); err == nil || !strings.Contains(err.Error(), "exceeds 3 bytes") {
		t.Fatalf("ReadFileBytes, too large: %v", err)
	}
	if b, err := m.ReadFileBytes(ctx, pod, "/workspace/ok.txt", 6); err != nil || string(b) != "a\nb\nc\n" {
		t.Fatalf("ReadFileBytes, exactly the limit: %q %v", b, err)
	}
}
