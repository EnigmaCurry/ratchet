package sandbox

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

type streamTestEnv struct {
	m       *SandboxManager
	f       *fakeDocker
	wsRoot  string
	outside string
	pod     model.Pod
}

// streamArgsToDisk rewrites a workspaceStreamPy exec's argv so the root and
// path point at the on-disk temp workspace.
func (e *streamTestEnv) streamArgsToDisk(cfg ExecConfig) []string {
	args := append([]string{"-c", workspaceStreamPy}, cfg.Cmd[3:]...)
	// args: -c script op root path [offset length]
	if len(args) >= 4 {
		args[3] = e.wsRoot
	}
	if len(args) >= 5 {
		p := args[4]
		if p == workspaceDir {
			args[4] = e.wsRoot
		} else if strings.HasPrefix(p, workspaceDir+"/") {
			args[4] = filepath.Join(e.wsRoot, strings.TrimPrefix(p, workspaceDir+"/"))
		}
	}
	return args
}

func isWorkspaceStreamExec(cfg ExecConfig) bool {
	return len(cfg.Cmd) >= 4 && cfg.Cmd[0] == "python3" && cfg.Cmd[1] == "-c" && cfg.Cmd[2] == workspaceStreamPy
}

// newStreamTestEnv wires a SandboxManager whose workspaceStreamPy execs run the
// real python3 script against a temporary on-disk /workspace (real symlinks,
// FIFOs, realpath confinement).
func newStreamTestEnv(t *testing.T) *streamTestEnv {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	base := t.TempDir()
	e := &streamTestEnv{wsRoot: filepath.Join(base, "workspace"), outside: filepath.Join(base, "outside"), pod: testPod("stream")}
	for _, d := range []string{e.wsRoot, e.outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	e.m, e.f = newTestManager(t, "", nil)
	e.f.pythonHandler = func(cfg ExecConfig, _ []byte) (string, string, int) {
		if cfg.User != sandboxUserSpec {
			t.Errorf("exec user = %q, want %q", cfg.User, sandboxUserSpec)
		}
		if !isWorkspaceStreamExec(cfg) {
			return "", "", 0
		}
		cmd := exec.Command("python3", e.streamArgsToDisk(cfg)...)
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		code := 0
		if err := cmd.Run(); err != nil {
			var ee *exec.ExitError
			if !errors.As(err, &ee) {
				return "", err.Error(), 1
			}
			code = ee.ExitCode()
		}
		return out.String(), errb.String(), code
	}
	return e
}

func (e *streamTestEnv) write(t *testing.T, rel string, data []byte) string {
	t.Helper()
	p := filepath.Join(e.wsRoot, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func patternBytes(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

func TestStatWorkspaceFile(t *testing.T) {
	e := newStreamTestEnv(t)
	ctx := context.Background()
	disk := e.write(t, "media/clip.mp4", patternBytes(1234))
	mt := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	if err := os.Chtimes(disk, mt, mt); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.outside, "secret.mp4"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(e.outside, "secret.mp4"), filepath.Join(e.wsRoot, "escape.mp4")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(e.outside, filepath.Join(e.wsRoot, "escdir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(disk, filepath.Join(e.wsRoot, "inside-link.mp4")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(e.wsRoot, "nope"), filepath.Join(e.wsRoot, "broken.mp4")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(e.wsRoot, "pipe.mp4"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := e.m.StatWorkspaceFile(ctx, e.pod, "/workspace/media/clip.mp4")
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if st.IsDir || st.Size != 1234 || !st.ModTime.Equal(mt) || st.Path != "/workspace/media/clip.mp4" {
		t.Fatalf("stat = %+v", st)
	}
	st, err = e.m.StatWorkspaceFile(ctx, e.pod, "/workspace/inside-link.mp4")
	if err != nil || st.Size != 1234 {
		t.Fatalf("inside symlink stat = %+v, %v", st, err)
	}
	st, err = e.m.StatWorkspaceFile(ctx, e.pod, "/workspace/media")
	if err != nil || !st.IsDir {
		t.Fatalf("dir stat = %+v, %v", st, err)
	}
	for _, p := range []string{"/workspace/missing.mp4", "/workspace/broken.mp4"} {
		if _, err := e.m.StatWorkspaceFile(ctx, e.pod, p); !errors.Is(err, model.ErrWorkspaceNotFound) || !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: err = %v, want not found", p, err)
		}
	}
	for _, p := range []string{"/workspace/escape.mp4", "/workspace/escdir/secret.mp4", "/etc/passwd", "/workspace/../etc/passwd"} {
		if _, err := e.m.StatWorkspaceFile(ctx, e.pod, p); !errors.Is(err, model.ErrWorkspaceInvalidPath) {
			t.Fatalf("%s: err = %v, want invalid path", p, err)
		}
	}
	if _, err := e.m.StatWorkspaceFile(ctx, e.pod, "/workspace/pipe.mp4"); !errors.Is(err, model.ErrWorkspaceNotRegularFile) {
		t.Fatalf("fifo: err = %v, want not regular", err)
	}
}

func TestOpenWorkspaceFileRange(t *testing.T) {
	e := newStreamTestEnv(t)
	ctx := context.Background()
	data := patternBytes(20<<20 + 17) // above the old 16 MiB ReadFileBytes cap
	e.write(t, "big.mkv", data)
	e.write(t, "empty.mp4", nil)
	if err := os.WriteFile(filepath.Join(e.outside, "secret.mp4"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(e.outside, "secret.mp4"), filepath.Join(e.wsRoot, "escape.mp4")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(e.wsRoot, "dir.mp4"), 0o755); err != nil {
		t.Fatal(err)
	}

	read := func(path string, off, n int64) ([]byte, error) {
		rc, err := e.m.OpenWorkspaceFileRange(ctx, e.pod, path, off, n)
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		return io.ReadAll(rc)
	}
	size := int64(len(data))
	cases := [][2]int64{{0, size}, {0, 10}, {5, 100}, {size - 4, 4}, {16 << 20, 70000}, {size - 10, 1000}, {size, 5}, {7, 0}}
	for _, c := range cases {
		got, err := read("/workspace/big.mkv", c[0], c[1])
		if err != nil {
			t.Fatalf("range %v: %v", c, err)
		}
		end := c[0] + c[1]
		if end > size {
			end = size
		}
		if !bytes.Equal(got, data[c[0]:end]) {
			t.Fatalf("range %v: got %d bytes, want %d (content mismatch)", c, len(got), end-c[0])
		}
	}
	if got, err := read("/workspace/empty.mp4", 0, 0); err != nil || len(got) != 0 {
		t.Fatalf("empty: %d bytes, %v", len(got), err)
	}
	if _, err := read("/workspace/escape.mp4", 0, 6); !errors.Is(err, model.ErrWorkspaceInvalidPath) {
		t.Fatalf("escape: err = %v", err)
	}
	if _, err := read("/workspace/dir.mp4", 0, 6); !errors.Is(err, model.ErrWorkspaceNotRegularFile) {
		t.Fatalf("dir: err = %v", err)
	}
	if _, err := read("/workspace/missing.mp4", 0, 6); !errors.Is(err, model.ErrWorkspaceNotFound) {
		t.Fatalf("missing: err = %v", err)
	}
	if _, err := read("/etc/passwd", 0, 6); !errors.Is(err, model.ErrWorkspaceInvalidPath) {
		t.Fatalf("outside: err = %v", err)
	}
	if _, err := read("/workspace/big.mkv", -1, 6); !errors.Is(err, model.ErrWorkspaceInvalidPath) {
		t.Fatalf("negative offset: err = %v", err)
	}
}

func TestWorkspaceStreamLockedPodDoesNotBootContainer(t *testing.T) {
	e := newStreamTestEnv(t)
	e.m.SetKeyring(&fakeKeyring{deks: map[string][]byte{}})
	encPod := testPod("locked-stream")
	encPod.Encrypted = true
	ctx := context.Background()
	if _, err := e.m.StatWorkspaceFile(ctx, encPod, "/workspace/a.mp4"); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("stat locked = %v", err)
	}
	if _, err := e.m.OpenWorkspaceFileRange(ctx, encPod, "/workspace/a.mp4", 0, 1); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("open locked = %v", err)
	}
	e.f.mu.Lock()
	_, booted := e.f.containers["ratchet-pod-locked-stream"]
	e.f.mu.Unlock()
	if booted {
		t.Fatal("locked encrypted Pod must not boot a container")
	}
}

// installStreamingPython makes read-op execs stream the real python3 output
// through the attach connection as it is produced (like a real daemon), and
// reports each python process's exit on the returned channel.
func (e *streamTestEnv) installStreamingPython(t *testing.T) <-chan error {
	exited := make(chan error, 16)
	e.f.streamHandler = func(cfg ExecConfig, _ io.Reader, stdout io.Writer) bool {
		if !isWorkspaceStreamExec(cfg) || cfg.Cmd[3] != "read" {
			return false
		}
		cmd := exec.Command("python3", e.streamArgsToDisk(cfg)...)
		cmd.Stdout = stdout
		cmd.Stderr = io.Discard
		exited <- cmd.Run()
		return true
	}
	return exited
}

func TestOpenWorkspaceFileRangeCloseAbortsExec(t *testing.T) {
	e := newStreamTestEnv(t)
	exited := e.installStreamingPython(t)
	// A sparse 1 GiB file: far more than socket buffers can absorb.
	f, err := os.Create(filepath.Join(e.wsRoot, "huge.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(1 << 30); err != nil {
		t.Fatal(err)
	}
	f.Close()

	rc, err := e.m.OpenWorkspaceFileRange(context.Background(), e.pod, "/workspace/huge.mp4", 0, 1<<30)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	// The per-Pod mutex is not held while the stream is open.
	ps := e.m.getPodState(podKey(e.pod))
	if !ps.mu.TryLock() {
		t.Fatal("per-Pod mutex must be released while streaming")
	}
	ps.mu.Unlock()

	buf := make([]byte, 256<<10)
	if _, err := io.ReadFull(rc, buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	closed := make(chan struct{})
	go func() {
		_ = rc.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return")
	}
	_ = rc.Close() // idempotent
	if _, err := rc.Read(buf); err == nil {
		t.Fatal("Read after Close should fail")
	}
	select {
	case <-exited: // python saw EPIPE and exited
	case <-time.After(15 * time.Second):
		t.Fatal("in-container reader did not exit after Close")
	}
}

func TestOpenWorkspaceFileRangeContextCancel(t *testing.T) {
	e := newStreamTestEnv(t)
	exited := e.installStreamingPython(t)
	f, err := os.Create(filepath.Join(e.wsRoot, "huge.webm"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(1 << 30); err != nil {
		t.Fatal(err)
	}
	f.Close()

	ctx, cancel := context.WithCancel(context.Background())
	rc, err := e.m.OpenWorkspaceFileRange(ctx, e.pod, "/workspace/huge.webm", 100, 1<<29)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer rc.Close()
	buf := make([]byte, 64<<10)
	if _, err := io.ReadFull(rc, buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	cancel()

	var wg sync.WaitGroup
	wg.Add(1)
	readErr := make(chan error, 1)
	go func() {
		defer wg.Done()
		_, err := io.Copy(io.Discard, rc)
		readErr <- err
	}()
	select {
	case err := <-readErr:
		if err == nil {
			t.Fatal("expected an error after ctx cancel, got clean EOF")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("reader did not unblock after ctx cancel")
	}
	wg.Wait()
	select {
	case <-exited:
	case <-time.After(15 * time.Second):
		t.Fatal("in-container reader did not exit after ctx cancel")
	}
}
