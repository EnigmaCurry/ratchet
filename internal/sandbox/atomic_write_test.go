package sandbox

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// atomicWriteRunner runs atomicWriteScript for path with data on stdin,
// claiming size bytes; tmpDir is its TMPDIR.
type atomicWriteRunner func(t *testing.T, tmpDir, path string, data string, size int) (string, error)

func hostAtomicWrite(t *testing.T, tmpDir, path, data string, size int) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", atomicWriteScript, "sh", path, strconv.Itoa(size), "n1")
	cmd.Env = append(os.Environ(), "TMPDIR="+tmpDir)
	cmd.Stdin = strings.NewReader(data)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// podmanAtomicWrite runs the script in image (dash in Debian, busybox in
// Alpine) as the host user, with the test's directory mounted at its own path.
func podmanAtomicWrite(image string) atomicWriteRunner {
	return func(t *testing.T, tmpDir, path, data string, size int) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		root := filepath.Dir(tmpDir)
		cmd := exec.CommandContext(ctx, "podman", "run", "--rm", "-i", "--network=none", "--userns=keep-id",
			"-v", root+":"+root, "-e", "TMPDIR="+tmpDir, image,
			"sh", "-c", atomicWriteScript, "sh", path, strconv.Itoa(size), "n1")
		cmd.Stdin = strings.NewReader(data)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
}

func inode(t *testing.T, p string) uint64 {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Sys().(*syscall.Stat_t).Ino
}

func readOrEmpty(p string) string {
	b, _ := os.ReadFile(p)
	return string(b)
}

// TestAtomicWriteScript (backlog #109 review F2): WriteFile, EditFile and
// WriteFileBytesIfActive replace a file atomically, never truncating it
// first, so a write aborted by a Lock or cancelled by its caller leaves the
// old content; and they keep what the in-place `cat > file` they replace
// kept (mode, symlinks written through, owner and hard links). Run with the
// host's sh, and (without -short, when Podman has the images) with dash and
// busybox in the images Pods are built from.
func TestAtomicWriteScript(t *testing.T) {
	runners := map[string]atomicWriteRunner{"host-sh": hostAtomicWrite}
	if !testing.Short() {
		if _, err := exec.LookPath("podman"); err == nil {
			for name, image := range map[string]string{"dash": "docker.io/library/debian:trixie-slim", "busybox": "docker.io/library/alpine:latest"} {
				if exec.Command("podman", "image", "exists", image).Run() == nil {
					runners[name] = podmanAtomicWrite(image)
				}
			}
		}
	}
	for name, run := range runners {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			tmpDir := filepath.Join(root, "tmp")
			ws := filepath.Join(root, "ws")
			for _, d := range []string{tmpDir, ws} {
				if err := os.Mkdir(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			write := func(p, data string, size int) error {
				out, err := run(t, tmpDir, p, data, size)
				if err != nil {
					t.Logf("write %s: %v: %s", p, err, out)
				}
				return err
			}
			defer func() {
				for _, d := range []string{ws, tmpDir} {
					filepath.Walk(d, func(p string, _ os.FileInfo, _ error) error {
						if strings.Contains(p, "ratchet-tmp-") || strings.Contains(p, "ratchet-write-") {
							t.Errorf("temporary file left: %s", p)
						}
						return nil
					})
				}
			}()

			// A new file in a new directory, with the mode cat > would give it.
			p := filepath.Join(ws, "new", "a.txt")
			if err := write(p, "hello\n", 6); err != nil {
				t.Fatal("new file failed")
			}
			if got := readOrEmpty(p); got != "hello\n" {
				t.Fatalf("new file = %q", got)
			}
			if fi, _ := os.Stat(p); fi.Mode().Perm()&0o600 != 0o600 || fi.Mode().Perm()&0o111 != 0 {
				t.Errorf("new file mode %v", fi.Mode())
			}

			// An existing executable: replaced by rename, mode kept.
			x := filepath.Join(ws, "run.sh")
			if err := os.WriteFile(x, []byte("old"), 0o750); err != nil {
				t.Fatal(err)
			}
			os.Chmod(x, 0o750)
			before := inode(t, x)
			if err := write(x, "#!/bin/sh\n", 10); err != nil {
				t.Fatal("rewrite failed")
			}
			if got := readOrEmpty(x); got != "#!/bin/sh\n" {
				t.Fatalf("rewritten = %q", got)
			}
			if fi, _ := os.Stat(x); fi.Mode().Perm() != 0o750 {
				t.Errorf("mode after rewrite %v, want 0750", fi.Mode().Perm())
			}
			if inode(t, x) == before {
				t.Error("rewritten in place, not by rename")
			}

			// Data cut short (a cancelled client closes stdin early): refused,
			// the old content stays whole.
			if err := write(x, "#!/bin/sh\necho ha", 100); err == nil {
				t.Fatal("short write accepted")
			}
			if got := readOrEmpty(x); got != "#!/bin/sh\n" {
				t.Fatalf("after a short write = %q, want the old content", got)
			}

			// A symlink is written through; the link stays a link.
			real := filepath.Join(ws, "real.txt")
			link := filepath.Join(ws, "link.txt")
			os.WriteFile(real, []byte("r0"), 0o640)
			os.Chmod(real, 0o640) // whatever the umask
			if err := os.Symlink("real.txt", link); err != nil {
				t.Fatal(err)
			}
			if err := write(link, "r1", 2); err != nil {
				t.Fatal("write through symlink failed")
			}
			if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
				t.Error("symlink replaced by a file")
			}
			if got := readOrEmpty(real); got != "r1" {
				t.Errorf("symlink target = %q", got)
			}
			if fi, _ := os.Stat(real); fi.Mode().Perm() != 0o640 {
				t.Errorf("symlink target mode %v", fi.Mode().Perm())
			}

			// A file with another hard link is rewritten in place (links kept).
			h1, h2 := filepath.Join(ws, "h1"), filepath.Join(ws, "h2")
			os.WriteFile(h1, []byte("h0"), 0o644)
			if err := os.Link(h1, h2); err != nil {
				t.Fatal(err)
			}
			hi := inode(t, h1)
			if err := write(h1, "h1-new", 6); err != nil {
				t.Fatal("hard-linked write failed")
			}
			if readOrEmpty(h2) != "h1-new" || inode(t, h1) != hi {
				t.Errorf("hard link broken: h2 = %q", readOrEmpty(h2))
			}
			if err := write(h1, "short", 99); err == nil || readOrEmpty(h1) != "h1-new" {
				t.Errorf("short in-place write: err %v, content %q", err, readOrEmpty(h1))
			}

			// A FIFO is refused at once, never opened.
			fifo := filepath.Join(ws, "fifo")
			if err := syscall.Mkfifo(fifo, 0o644); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			if err := write(fifo, "x", 1); err == nil {
				t.Error("write to a FIFO accepted")
			}
			if d := time.Since(start); d > 20*time.Second {
				t.Errorf("FIFO write took %s", d)
			}

			// A writable file in a directory the user cannot write: staged in
			// TMPDIR, then rewritten in place.
			if os.Geteuid() != 0 {
				ro := filepath.Join(ws, "ro")
				os.Mkdir(ro, 0o755)
				f := filepath.Join(ro, "f")
				os.WriteFile(f, []byte("f0"), 0o666)
				os.Chmod(ro, 0o555)
				defer os.Chmod(ro, 0o755)
				if err := write(f, "f1", 2); err != nil {
					t.Fatal("write in a read-only directory failed")
				}
				if got := readOrEmpty(f); got != "f1" {
					t.Errorf("file in read-only dir = %q", got)
				}
			}
		})
	}
}

// TestWriteFileAtomicAbortKeepsOldContent: WriteFile goes through
// writeFileAtomic, so a write a Lock aborts mid-stream reports an error and
// leaves the old content (the fake engine applies the script's size check).
func TestWriteFileAtomicAbortKeepsOldContent(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("plain")
	ctx := context.Background()
	if err := m.WriteFile(ctx, pod, "/workspace/a.txt", "old content"); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	f.mu.Lock()
	f.streamHandler = func(cfg ExecConfig, _ io.Reader, _ io.Writer) bool {
		if len(cfg.Cmd) >= 3 && strings.Contains(cfg.Cmd[2], "# ratchet-atomic-write") {
			entered <- struct{}{}
			<-release // the data never all arrives
			return true
		}
		return false
	}
	f.mu.Unlock()
	errc := make(chan error, 1)
	go func() { errc <- m.WriteFile(ctx, pod, "/workspace/a.txt", "new content") }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("WriteFile did not use the atomic write")
	}
	if err := m.ResetPodVM(ctx, pod); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-errc:
		if err == nil {
			t.Fatal("aborted WriteFile succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("aborted WriteFile never returned")
	}
	if got := f.getFS("/workspace/a.txt"); got != "old content" {
		t.Fatalf("after an aborted write = %q, want the old content", got)
	}
	f.mu.Lock()
	f.streamHandler = nil
	f.mu.Unlock()
	if err := m.EditFile(ctx, pod, "/workspace/a.txt", "old", "edited"); err != nil {
		t.Fatal(err)
	}
	if got := f.getFS("/workspace/a.txt"); got != "edited content" {
		t.Fatalf("EditFile = %q", got)
	}
}
