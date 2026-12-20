package sandbox

import (
	"bytes"
	"context"
	"errors"
	"io"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// isUserFileExec reports whether cfg is a readUserFile exec, of a path
// ending in suffix.
func isUserFileExec(cfg ExecConfig, suffix string) bool {
	return len(cfg.Cmd) == 12 && cfg.Cmd[0] == "/usr/bin/env" && strings.Contains(cfg.Cmd[6], "# ratchet-userfile") && strings.HasSuffix(cfg.Cmd[9], suffix)
}

// TestExecOutputIsCapped (backlog #112): an exec whose stdout never ends (a
// planted tool, a read of /dev/zero) is cut off at execStdoutMax and fails,
// instead of growing the server's memory; stderr is cut at execStderrMax.
func TestExecOutputIsCapped(t *testing.T) {
	m, f, _, ps := bootPodWithJob(t, false)
	prevOut, prevErr := execStdoutMax, execStderrMax
	execStdoutMax, execStderrMax = 1<<20, 4<<10
	t.Cleanup(func() { execStdoutMax, execStderrMax = prevOut, prevErr })
	chunk := bytes.Repeat([]byte("z"), 64<<10)
	var sent atomic.Int64
	f.mu.Lock()
	f.streamHandler = func(cfg ExecConfig, _ io.Reader, stdout io.Writer) bool {
		if len(cfg.Cmd) == 0 || cfg.Cmd[0] != "/fake/flood" {
			return false
		}
		for sent.Load() < 1<<30 {
			if _, err := stdout.Write(chunk); err != nil {
				break
			}
			sent.Add(int64(len(chunk)))
		}
		return true
	}
	f.mu.Unlock()
	var ms0, ms1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&ms0)
	start := time.Now()
	_, _, _, err := m.execInContainer(context.Background(), ps.containerID, ExecConfig{AttachStdout: true, Cmd: []string{"/fake/flood"}}, false)
	runtime.ReadMemStats(&ms1)
	if !errors.Is(err, errExecOutputTooLarge) {
		t.Fatalf("err = %v, want errExecOutputTooLarge", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("took %s", d)
	}
	if grew := ms1.TotalAlloc - ms0.TotalAlloc; grew > 64<<20 {
		t.Fatalf("allocated %d MiB", grew>>20)
	}
	t.Logf("cut off after %d KiB sent", sent.Load()>>10)

	f.mu.Lock()
	f.streamHandler = nil
	f.mu.Unlock()
	f.setFS("/workspace/fine", "fine")
	so, _, code, err := m.execInContainer(context.Background(), ps.containerID, cleanUserExec(ExecConfig{AttachStdout: true}, nil, "cat", "/workspace/fine"), false)
	if err != nil || code != 0 || so != "fine" {
		t.Fatalf("a normal exec: %q %d %v", so, code, err)
	}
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

// TestChattyBootstrapBoots (backlog #112, review N1): a bootstrap.sh that
// prints past StartExecAttached's cap still boots (only the end of its
// output is kept), and a directory listing past it fails with a clear error.
func TestChattyBootstrapBoots(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	prev := execStdoutMax
	execStdoutMax = 1 << 20
	t.Cleanup(func() { execStdoutMax = prev })
	pod := testPod("chatty")
	f.mu.Lock()
	f.fs["/workspace/etc/bootstrap.sh"] = strings.Repeat("boot output\n", (3<<20)/12)
	f.executable["/workspace/etc/bootstrap.sh"] = true
	f.mu.Unlock()
	if err := m.EnsurePodResources(context.Background(), pod); err != nil {
		t.Fatalf("EnsurePodResources with a chatty bootstrap: %v", err)
	}

	f.pythonHandler = func(cfg ExecConfig, _ []byte) (string, string, int) {
		return "[" + strings.Repeat(`{"n":"x","d":false,"s":1,"m":0},`, (2<<20)/32) + `{"n":"y"}]`, "", 0
	}
	_, err := m.ListWorkspaceDir(context.Background(), pod, "/workspace")
	if err == nil || !strings.Contains(err.Error(), "too many entries to list") {
		t.Fatalf("ListWorkspaceDir past the cap: %v", err)
	}
}

func TestTailBufferKeepsTheEnd(t *testing.T) {
	tb := &tailBuffer{max: 8}
	for _, p := range []string{"abc", "defghij", "klmnopqrstuvwxyz", "0"} {
		if n, err := tb.Write([]byte(p)); err != nil || n != len(p) {
			t.Fatalf("Write %q = %d, %v", p, n, err)
		}
	}
	if got := string(tb.buf); got != "tuvwxyz0" {
		t.Fatalf("tail = %q", got)
	}
}
