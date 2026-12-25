package sandbox

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/bashgate"
)

// atomicWritePrefix returns the argv prefix (none for the host's sh, a
// podman run for an image) that runs a write command with root (the test's
// scratch directory) mounted at its own path.
type atomicWritePrefix func(root string) []string

// runAtomicWrite runs writeFileExec's command (env -i, the sentinel trap,
// atomicWriteScript), after prefix if any, and fails unless the script
// printed its sentinel.
func runAtomicWrite(prefix []string, path, data string, size int) (string, error) {
	ec := writeFileExec(path, size, pathFollow)
	return runAtomicWriteCmd(prefix, ec, ec.Cmd, data)
}

// runAtomicWriteCmd runs cmd (ec's own or a wrapper of it) after prefix and
// checks ec's sentinel.
func runAtomicWriteCmd(prefix []string, ec ExecConfig, cmd []string, data string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if prefix == nil { // on this host, where a write must not sweep the real /tmp
		tmp, err := os.MkdirTemp("", "write")
		if err != nil {
			return "", err
		}
		defer os.RemoveAll(tmp)
		cmd = withTMPDIR(cmd, tmp)
	}
	argv := append(append([]string(nil), prefix...), cmd...)
	c := exec.CommandContext(ctx, argv[0], argv[1:]...)
	c.Stdin = strings.NewReader(data)
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr
	err := c.Run()
	if err == nil {
		err = checkRootExec(ec, stdout.Bytes(), "write")
	}
	return stdout.String() + stderr.String(), err
}

// withTMPDIR gives cmd, an env -i …, a TMPDIR unless it has one.
func withTMPDIR(cmd []string, dir string) []string {
	if slices.ContainsFunc(cmd, func(a string) bool { return strings.HasPrefix(a, "TMPDIR=") }) {
		return cmd
	}
	return slices.Insert(slices.Clone(cmd), 2, "TMPDIR="+dir)
}

// podmanAtomicWrite runs it in image (dash in Debian, busybox in Alpine) as
// the host user.
func podmanAtomicWrite(image string) atomicWritePrefix {
	return func(root string) []string {
		return []string{"podman", "run", "--rm", "-i", "--network=none", "--userns=keep-id", "-v", root + ":" + root, image}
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
	runners := map[string]atomicWritePrefix{"host-sh": func(string) []string { return nil }}
	if !testing.Short() {
		if _, err := exec.LookPath("podman"); err == nil {
			for name, image := range map[string]string{"dash": "docker.io/library/debian:trixie-slim", "busybox": "docker.io/library/alpine:latest"} {
				if exec.Command("podman", "image", "exists", image).Run() == nil {
					runners[name] = podmanAtomicWrite(image)
				}
			}
		}
	}
	for name, mkPrefix := range runners {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			prefix := mkPrefix(root)
			tmpDir := filepath.Join(root, "tmp")
			ws := filepath.Join(root, "ws")
			for _, d := range []string{tmpDir, ws} {
				if err := os.Mkdir(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			write := func(p, data string, size int) error {
				out, err := runAtomicWrite(prefix, p, data, size)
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

			// A later write to a directory sweeps the temporary files a
			// killed write left there (#114 N2), and only those: exact
			// pattern, regular file of ours, an hour old.
			sw := filepath.Join(root, "sweep")
			os.Mkdir(sw, 0o755)
			hex16 := "0123456789abcdef"
			old := time.Now().Add(-2 * time.Hour)
			plant := func(name string) string {
				p := filepath.Join(sw, name)
				if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				os.Chtimes(p, old, old)
				return p
			}
			stale := plant(".a.txt.ratchet-tmp-123-" + hex16)
			fresh := filepath.Join(sw, ".b.txt.ratchet-tmp-77-"+hex16)
			os.WriteFile(fresh, []byte("x"), 0o600)
			keep := []string{
				fresh,
				plant("a.txt.ratchet-tmp-123-" + hex16),          // no leading dot
				plant(".a.txt.ratchet-tmp-12x-" + hex16),         // PID not digits
				plant(".a.txt.ratchet-tmp-123-abc"),              // short nonce
				plant(".a.txt.ratchet-tmp-123-" + hex16 + "0"),   // long nonce
				plant(".a.txt.ratchet-tmp-123-0123456789ABCDEF"), // not lowercase hex
				plant(".a.txt.ratchet-tmp--" + hex16),            // no PID
			}
			ldir := filepath.Join(sw, ".d.ratchet-tmp-1-"+hex16)
			os.Mkdir(ldir, 0o755)
			os.Chtimes(ldir, old, old)
			// T1: old symlinks matching either form, to an old regular file
			// of ours, so that only the ! -L check keeps them (find reads
			// the link's own mtime: touch -h makes it old).
			ltarget := plant("link-target.txt")
			llink := filepath.Join(sw, ".l.ratchet-tmp-1-"+hex16)
			slink := filepath.Join(sw, ".ratchet-tmp-2-"+hex16)
			for _, l := range []string{llink, slink} {
				if err := os.Symlink(ltarget, l); err != nil {
					t.Fatal(err)
				}
				if out, err := exec.Command("touch", "-h", "-t", "200001010000", l).CombinedOutput(); err != nil {
					t.Fatalf("touch -h: %v: %s", err, out)
				}
			}
			// The short form for long names (#115 L1): swept on the same
			// strict terms.
			sstale := plant(".ratchet-tmp-123-" + hex16)
			sfresh := filepath.Join(sw, ".ratchet-tmp-78-"+hex16)
			os.WriteFile(sfresh, []byte("x"), 0o600)
			sdir := filepath.Join(sw, ".ratchet-tmp-3-"+hex16)
			os.Mkdir(sdir, 0o755)
			os.Chtimes(sdir, old, old)
			keep = append(keep, ldir, llink, slink, ltarget, sfresh, sdir,
				plant("ratchet-tmp-123-"+hex16),          // no leading dot
				plant(".ratchet-tmp-12x-"+hex16),         // PID not digits
				plant(".ratchet-tmp-123-abc"),            // short nonce
				plant(".ratchet-tmp-123-"+hex16+"0"),     // long nonce
				plant(".ratchet-tmp--"+hex16),            // no PID
				plant("..ratchet-tmp-123-"+hex16+".bak"), // suffix after the nonce
			)
			if err := write(filepath.Join(sw, "new.txt"), "n", 1); err != nil {
				t.Fatal("write into the sweep directory failed")
			}
			for _, st := range []string{stale, sstale} {
				if _, err := os.Lstat(st); !os.IsNotExist(err) {
					t.Errorf("stale temporary file of ours %s not swept: %v", filepath.Base(st), err)
				}
			}
			for _, k := range keep {
				if _, err := os.Lstat(k); err != nil {
					t.Errorf("sweep removed %s: %v", filepath.Base(k), err)
				}
			}

			// Names of 250 and 255 bytes (NAME_MAX), whose descriptive
			// temporary name would not fit (#115 L1): new, rewritten with
			// the mode kept, a short write refused; nothing left behind
			// (the deferred check walks ws).
			// Multibyte names too (#115 review): 120 x "é" (240 bytes) and
			// 85 x "€" (255 bytes) are short in characters, so a script that
			// counted characters (${#b}, as busybox does for UTF-8) would
			// pick the descriptive temporary name and pass NAME_MAX.
			for _, name := range []string{
				strings.Repeat("l", 246) + ".txt",
				strings.Repeat("l", 251) + ".txt",
				strings.Repeat("é", 120),
				strings.Repeat("€", 85),
			} {
				n := fmt.Sprintf("%d-byte/%d-char", len(name), utf8.RuneCountInString(name))
				lp := filepath.Join(ws, name)
				if err := write(lp, "one", 3); err != nil {
					t.Fatalf("%s name: new file failed", n)
				}
				os.Chmod(lp, 0o750)
				if err := write(lp, "two!", 4); err != nil {
					t.Fatalf("%s name: rewrite failed", n)
				}
				if got := readOrEmpty(lp); got != "two!" {
					t.Fatalf("%s name = %q", n, got)
				}
				if fi, _ := os.Stat(lp); fi.Mode().Perm() != 0o750 {
					t.Errorf("%s name: mode %v", n, fi.Mode().Perm())
				}
				if err := write(lp, "cut", 99); err == nil || readOrEmpty(lp) != "two!" {
					t.Errorf("%s name: short write: err %v, content %q", n, err, readOrEmpty(lp))
				}
			}

			// T2: fail() removes the temporary file only once this run
			// created it. A file already at the exact temporary path (same
			// PID: the planter execs the write shell; same nonce) makes the
			// create fail, and must survive with the target untouched.
			t2 := filepath.Join(root, "t2")
			os.Mkdir(t2, 0o755)
			for _, name := range []string{"f.txt", strings.Repeat("g", 251) + ".txt"} {
				target := filepath.Join(t2, name)
				os.WriteFile(target, []byte("orig"), 0o644)
				ec := writeFileExec(target, 3, pathFollow)
				cmd := append([]string{ec.Cmd[0], ec.Cmd[1], ec.Cmd[2], ec.Cmd[3], "/bin/sh", "-c",
					`b=${2##*/}; if [ ${#b} -gt 200 ]; then b=; else b=.$b; fi
p=${2%/*}/$b.ratchet-tmp-$$-$4
printf planted > "$p"
s=$1; shift
exec /bin/sh -c "$s" sh "$@"`, "sh", ec.Cmd[6]}, ec.Cmd[8:]...)
				out, err := runAtomicWriteCmd(prefix, ec, cmd, "new")
				if err == nil {
					t.Fatalf("%s: write succeeded although its temporary path was taken: %s", name[:5], out)
				}
				if got := readOrEmpty(target); got != "orig" {
					t.Errorf("%s: target = %q", name[:5], got)
				}
				planted, _ := filepath.Glob(filepath.Join(t2, "*ratchet-tmp-*")) // Go's * matches a leading dot
				if len(planted) != 1 || readOrEmpty(planted[0]) != "planted" {
					t.Fatalf("%s: pre-existing temporary-path file removed or changed: %q (%s)", name[:5], planted, out)
				}
				os.Remove(planted[0])
			}

			// A writable file in a directory the user cannot write: staged in
			// /tmp (TMPDIR is emptied with the rest of the env), then rewritten in place.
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
		if strings.Contains(strings.Join(cfg.Cmd, " "), "# ratchet-atomic-write") {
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

// TestWriteFileNeedsSentinel (#114 N3): the write runs through userShellExec
// (env -i, the sandbox user, from /) and succeeds only when its per-call
// sentinel comes back: an image ENV such as LD_TRACE_LOADED_OBJECTS, which
// makes sh exit 0 without running the script, is a failed write.
func TestWriteFileNeedsSentinel(t *testing.T) {
	ec := writeFileExec("/workspace/a.txt", 3, pathFollow)
	if ec.User != sandboxUserSpec || ec.WorkingDir != "/" || ec.rootSentinel == "" {
		t.Fatalf("write exec: user %q dir %q sentinel %q", ec.User, ec.WorkingDir, ec.rootSentinel)
	}
	if len(ec.Cmd) < 6 || ec.Cmd[0] != "/usr/bin/env" || ec.Cmd[1] != "-i" || ec.Cmd[2] != rootExecPath || ec.Cmd[3] != sandboxHomeEnv || ec.Cmd[4] != "/bin/sh" {
		t.Fatalf("write exec cmd %q", ec.Cmd)
	}
	if !slices.Contains(ec.Env, "LD_PRELOAD=") || !slices.Contains(ec.Env, sandboxHomeEnv) {
		t.Fatalf("write exec env %q", ec.Env)
	}
	if writeFileExec("/workspace/a.txt", 3, pathFollow).rootSentinel == ec.rootSentinel {
		t.Fatal("sentinel reused")
	}

	m, f := newTestManager(t, "", nil)
	pod := testPod("plain")
	ctx := context.Background()
	if err := m.WriteFile(ctx, pod, "/workspace/a.txt", "old"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.rootExecSkip = true // the shell exits 0 without running anything
	f.mu.Unlock()
	if err := m.WriteFile(ctx, pod, "/workspace/a.txt", "new"); err == nil {
		t.Fatal("WriteFile succeeded although its script never ran")
	}
	if _, err := m.WriteFileBytesIfActive(ctx, pod, "/workspace/a.txt", []byte("new")); err == nil {
		t.Fatal("WriteFileBytesIfActive succeeded although its script never ran")
	}
	if err := m.EditFile(ctx, pod, "/workspace/a.txt", "old", "new"); err == nil {
		t.Fatal("EditFile succeeded although its script never ran")
	}
	if got := f.getFS("/workspace/a.txt"); got != "old" {
		t.Fatalf("content = %q", got)
	}

	// The same against a real glibc image whose ENV has the variable.
	if testing.Short() {
		return
	}
	image := "docker.io/library/debian:trixie-slim"
	if _, err := exec.LookPath("podman"); err != nil || exec.Command("podman", "image", "exists", image).Run() != nil {
		t.Logf("skipping the real LD_TRACE_LOADED_OBJECTS check: no podman or %s", image)
		return
	}
	root := t.TempDir()
	target := filepath.Join(root, "a.txt")
	if err := os.WriteFile(target, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runAtomicWrite([]string{"podman", "run", "--rm", "-i", "--network=none", "--userns=keep-id",
		"-e", "LD_TRACE_LOADED_OBJECTS=1", "-v", root + ":" + root, image}, target, "new", 3)
	if err == nil {
		t.Fatalf("write under LD_TRACE_LOADED_OBJECTS succeeded: %s", out)
	}
	if got := readOrEmpty(target); got != "old" {
		t.Fatalf("content = %q", got)
	}
	t.Logf("refused: %v", err)
}

// TestAtomicWriteScriptOtherOwner (#114 N1) pins the script's `! -O` branch
// in dash and busybox: in a container, root creates files in a directory
// everyone may write, then the sandbox uid (1000) writes them. A root-owned
// 0666 file is rewritten in place (owner kept); a root-owned 0644 one is
// refused with its content intact; a root-owned stale file matching the
// temporary-file pattern is not swept; nothing is left behind.
func TestAtomicWriteScriptOtherOwner(t *testing.T) {
	if testing.Short() {
		t.Skip("real Podman test skipped with -short")
	}
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skip("needs podman")
	}
	ec := writeFileExec("/w/x", 3, pathFollow)
	wrapped := ec.Cmd[6]
	const stale = "/w/.x.ratchet-tmp-1-0123456789abcdef"
	driver := `
printf '%s' "$AW" > /tmp/aw.sh
mkdir -p /w && chmod 777 /w
echo old > /w/f666 && chmod 666 /w/f666
echo old > /w/f644 && chmod 644 /w/f644
echo x > ` + stale + ` && touch -t 200001010000 ` + stale + `
if setpriv --reuid 1000 --regid 1000 --clear-groups true 2>/dev/null; then
	asuser() { setpriv --reuid 1000 --regid 1000 --clear-groups sh -c "$1"; }
else
	adduser -D -u 1000 u >/dev/null 2>&1
	asuser() { su u -s /bin/sh -c "$1"; }
fi
asuser 'id -u; printf new | /usr/bin/env -i PATH=/usr/bin:/bin /bin/sh /tmp/aw.sh /w/f666 3 aaaaaaaaaaaaaaaa'; echo "A_rc=$?"
echo "A_content=$(cat /w/f666) A_owner=$(stat -c %u /w/f666)"
asuser 'printf new | /usr/bin/env -i PATH=/usr/bin:/bin /bin/sh /tmp/aw.sh /w/f644 3 bbbbbbbbbbbbbbbb'; echo "C_rc=$?"
echo "C_content=$(cat /w/f644)"
[ -e ` + stale + ` ] && echo stale=kept || echo stale=gone
echo "left=$(ls -A /w | grep -c ratchet-tmp)"
`
	for name, image := range map[string]string{"dash": "docker.io/library/debian:trixie-slim", "busybox": "docker.io/library/alpine:latest"} {
		t.Run(name, func(t *testing.T) {
			if exec.Command("podman", "image", "exists", image).Run() != nil {
				t.Skipf("no %s", image)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			out, err := exec.CommandContext(ctx, "podman", "run", "--rm", "--network=none", "-e", "AW="+wrapped, image, "sh", "-c", driver).CombinedOutput()
			s := string(out)
			t.Logf("%s", s)
			if err != nil {
				t.Fatalf("podman: %v", err)
			}
			want := []string{"1000\n", "A_rc=0", "A_content=new A_owner=0", "C_content=old", "stale=kept", "left=1"}
			for _, w := range want {
				if !strings.Contains(s, w) {
					t.Errorf("missing %q", w)
				}
			}
			if strings.Contains(s, "C_rc=0") {
				t.Error("write to a root-owned 0644 file reported success")
			}
			aOut := s[:strings.Index(s, "A_rc=")]
			if !hasSentinelLine(ec, []byte(aOut)) {
				t.Error("in-place write printed no sentinel")
			}
			if hasSentinelLine(ec, []byte(s[strings.Index(s, "A_content="):])) {
				t.Error("refused write printed the sentinel")
			}
		})
	}
}

// eachRunner runs f as the host does it and as on an encrypted Pod, and both also in dash,
// the /bin/sh of the sandbox image, if the host has it. runner changes the command to that.
// gocryptfs does not open a file whose name is gone, nor change its mode, also not through
// /proc/self/fd, while its open descriptors go on working: cat and chmod are made to fail so.
func eachRunner(t *testing.T, name string, f func(t *testing.T, runner func(cmd []string))) {
	shells := []string{"/bin/sh"}
	if dash, err := exec.LookPath("dash"); err == nil {
		shells = append(shells, dash)
	}
	for _, sh := range shells {
		for _, encrypted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, %s, encrypted %v", name, filepath.Base(sh), encrypted), func(t *testing.T) {
				bin := t.TempDir()
				for _, tool := range []string{"cat", "chmod"} {
					real, err := exec.LookPath(tool)
					if err != nil {
						t.Fatal(err)
					}
					shim := "#!/bin/sh\nfor a; do case $a in /proc/self/fd/*) case $(readlink \"$a\") in *' (deleted)') echo \"" + tool + ": $a: No such file or directory\" >&2; exit 1 ;; esac ;; esac; done\nexec " + real + " \"$@\"\n"
					if err := os.WriteFile(filepath.Join(bin, tool), []byte(shim), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				f(t, func(cmd []string) {
					cmd[4] = sh
					if encrypted {
						cmd[2] = strings.Replace(cmd[2], "PATH=", "PATH="+bin+":", 1)
					}
				})
			})
		}
	}
}

// TestSweepOfTmp: a file staged in /tmp, for a folder without write access, and left there
// is swept by any later write, on the terms of those next to the target.
func TestSweepOfTmp(t *testing.T) {
	if !strings.Contains(atomicWriteScript, "t1=${TMPDIR:-/tmp}/ratchet-write-$$-$3;") {
		t.Fatal("the script stages under another name")
	}
	eachRunner(t, "sweep", func(t *testing.T, runner func(cmd []string)) {
		tmp, ws := t.TempDir(), t.TempDir()
		const nonce = "0123456789abcdef"
		plant := func(name string, age time.Duration) string {
			p := filepath.Join(tmp, name)
			if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			at := time.Now().Add(-age)
			if err := os.Chtimes(p, at, at); err != nil {
				t.Fatal(err)
			}
			return p
		}
		target := plant("target.txt", 2*time.Hour)
		link, dir := filepath.Join(tmp, "ratchet-write-1-"+nonce), filepath.Join(tmp, "ratchet-write-2-"+nonce)
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("touch", "-h", "-t", "200001010000", link, dir).CombinedOutput(); err != nil {
			t.Fatalf("touch -h: %v: %s", err, out)
		}
		keep := []string{
			target, link, dir,
			plant("ratchet-write-77-"+nonce, 50*time.Minute),
			plant("ratchet-write-12x-"+nonce, 2*time.Hour),
			plant("ratchet-write-1-2-"+nonce, 2*time.Hour),
			plant("ratchet-write--"+nonce, 2*time.Hour),
			plant("ratchet-write-123-abc", 2*time.Hour),
			plant("ratchet-write-123-"+nonce+"0", 2*time.Hour),
			plant("ratchet-write-123-0123456789ABCDEF", 2*time.Hour),
			plant("x.ratchet-write-123-"+nonce, 2*time.Hour),
		}
		// Below the two folders nothing is swept, whatever its name is.
		for _, below := range []string{filepath.Join(tmp, "sub"), filepath.Join(ws, "sub"), filepath.Join(ws, "sub", ".git")} {
			if err := os.Mkdir(below, 0o755); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"ratchet-write-123-", ".new.txt.ratchet-tmp-123-", ".ratchet-tmp-123-"} {
				p := filepath.Join(below, name+nonce)
				if err := os.Rename(plant("moved", 2*time.Hour), p); err != nil {
					t.Fatal(err)
				}
				keep = append(keep, p)
			}
		}
		for _, links := range []string{pathFollow, pathExact} {
			stale := plant("ratchet-write-123-"+nonce, 2*time.Hour)
			ec := writeFileExec(filepath.Join(ws, "new.txt"), 1, links)
			runner(ec.Cmd)
			cmd := slices.Insert(slices.Clone(ec.Cmd), 2, "TMPDIR="+tmp)
			if out, err := runAtomicWriteCmd(nil, ec, cmd, "n"); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			if _, err := os.Lstat(stale); !os.IsNotExist(err) {
				t.Errorf("links %q: the stale file is still there: %v", links, err)
			}
		}
		for _, k := range keep {
			if _, err := os.Lstat(k); err != nil {
				t.Errorf("removed %s: %v", k, err)
			}
		}
	})
}

// TestSweepOfOwnFilesOnly: the files of another user stay, and all files if it is not known
// who we are. The files are ours here; a stand-in for stat says that we are someone else.
func TestSweepOfOwnFilesOnly(t *testing.T) {
	eachRunner(t, "owner", func(t *testing.T, runner func(cmd []string)) {
		tmp, ws := t.TempDir(), t.TempDir()
		var stale []string
		for _, p := range []string{filepath.Join(tmp, "ratchet-write-"), filepath.Join(ws, ".f.ratchet-tmp-"), filepath.Join(ws, ".ratchet-tmp-")} {
			p += "123-0123456789abcdef"
			at := time.Now().Add(-2 * time.Hour)
			if err := os.WriteFile(p, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(p, at, at); err != nil {
				t.Fatal(err)
			}
			stale = append(stale, p)
		}
		for _, tc := range []struct {
			who, says string
			stay      bool
		}{
			{"someone else", fmt.Sprintf("echo %d; exit 0", os.Getuid()+1), true},
			{"nobody known", "exit 1", true},
			{"us", fmt.Sprintf("echo %d; exit 0", os.Getuid()), false},
		} {
			bin := t.TempDir()
			asked := filepath.Join(bin, "asked")
			shim := "#!/bin/sh\nPATH=${PATH#*:}\ncase \"$*\" in '-L -c %u /proc/self') : > '" + asked + "'; " + tc.says + " ;; esac\nexec stat \"$@\"\n"
			if err := os.WriteFile(filepath.Join(bin, "stat"), []byte(shim), 0o755); err != nil {
				t.Fatal(err)
			}
			for _, links := range []string{pathFollow, pathExact} {
				ec := writeFileExec(filepath.Join(ws, "f"), 1, links)
				runner(ec.Cmd)
				ec.Cmd[2] = strings.Replace(ec.Cmd[2], "PATH=", "PATH="+bin+":", 1)
				if out, err := runAtomicWriteCmd(nil, ec, withTMPDIR(ec.Cmd, tmp), "n"); err != nil {
					t.Fatalf("%s: %v: %s", tc.who, err, out)
				}
				if err := os.Remove(asked); err != nil {
					t.Fatalf("the script asks in another way who we are: %v", err)
				}
				for _, p := range stale {
					if _, err := os.Lstat(p); (err == nil) != tc.stay {
						t.Errorf("we are %s, links %q: %s: stays %v, want %v", tc.who, links, filepath.Base(p), err == nil, tc.stay)
					}
				}
			}
		}
	})
}

// TestSweepCost: a write starts as many processes in a full /tmp and a full target folder as in
// empty ones, also when all names there are of our form. Any process of the Pod can make them.
func TestSweepCost(t *testing.T) {
	eachRunner(t, "cost", func(t *testing.T, runner func(cmd []string)) {
		bin, tmp, ws := t.TempDir(), t.TempDir(), t.TempDir()
		started := filepath.Join(t.TempDir(), "started")
		// The shims stay first in PATH, so that what find starts is counted too.
		for _, tool := range []string{"cat", "chmod", "dirname", "find", "mkdir", "mv", "readlink", "rm", "stat", "wc"} {
			shim := "#!/bin/sh\necho " + tool + " >> '" + started + "'\nexec \"$(PATH=${PATH#*:}; command -v " + tool + ")\" \"$@\"\n"
			if err := os.WriteFile(filepath.Join(bin, tool), []byte(shim), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		write := func(links string) int {
			t.Helper()
			ec := writeFileExec(filepath.Join(ws, "f"), 1, links)
			runner(ec.Cmd)
			ec.Cmd[2] = strings.Replace(ec.Cmd[2], "PATH=", "PATH="+bin+":", 1)
			if out, err := runAtomicWriteCmd(nil, ec, withTMPDIR(ec.Cmd, tmp), "n"); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			tools := readOrEmpty(started)
			if err := os.Remove(started); err != nil {
				t.Fatal(err)
			}
			return strings.Count(tools, "\n")
		}
		plant := func(age time.Duration) (paths []string) {
			at := time.Now().Add(-age)
			for i := range 300 {
				for _, p := range []string{filepath.Join(tmp, "ratchet-write-"), filepath.Join(ws, ".f.ratchet-tmp-"), filepath.Join(ws, ".ratchet-tmp-")} {
					p = fmt.Sprintf("%s%d-%016x", p, i+1, i)
					if err := os.WriteFile(p, nil, 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Chtimes(p, at, at); err != nil {
						t.Fatal(err)
					}
					paths = append(paths, p)
				}
			}
			return paths
		}
		for _, links := range []string{pathFollow, pathExact} {
			write(links) // the target is there from now on
			empty := write(links)
			fresh := plant(time.Minute)
			if full := write(links); full != empty {
				t.Errorf("links %q: %d processes with %d fresh files, %d without", links, full, len(fresh), empty)
			}
			for _, p := range fresh {
				if _, err := os.Lstat(p); err != nil {
					t.Fatalf("a fresh file went: %v", err)
				}
			}
			stale := plant(2 * time.Hour)
			if full := write(links); full > empty+4 {
				t.Errorf("links %q: %d processes to remove %d files, %d without them", links, full, len(stale), empty)
			}
			for _, p := range stale {
				if _, err := os.Lstat(p); !os.IsNotExist(err) {
					t.Fatalf("a stale file is still there: %v", err)
				}
			}
		}
	})
}

// TestExactWrite: a write that was allowed for one path lands there or changes nothing,
// whatever has become a link since, before the write starts or while its data arrives.
func TestExactWrite(t *testing.T) {
	const old, key = "OLD CONFIG\n", "KEY\n"
	type tree struct{ root, app, git, config, ssh, sshConfig string }
	plant := func(t *testing.T) tree {
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		w := tree{root: root, app: root + "/app", git: root + "/app/.git", config: root + "/app/.git/config", ssh: root + "/home/.ssh", sshConfig: root + "/home/.ssh/config"}
		for p, s := range map[string]string{w.config: old, w.sshConfig: key} {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(s), 0o640); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(p, 0o640); err != nil { // whatever the umask
				t.Fatal(err)
			}
		}
		return w
	}
	do := func(t *testing.T, errs ...error) {
		t.Helper()
		for _, err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	// listing is every path below root, with its type, mode and content.
	listing := func(t *testing.T, root string) string {
		var b strings.Builder
		do(t, filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
			if err == nil {
				fmt.Fprintln(&b, p, fi.Mode(), readOrEmpty(p))
			}
			return err
		}))
		return b.String()
	}
	run := func(path, data, links string) (string, error) {
		ec := writeFileExec(path, len(data), links)
		return runAtomicWriteCmd(nil, ec, ec.Cmd, data)
	}

	swaps := map[string]func(t *testing.T, w tree){
		"file": func(t *testing.T, w tree) { do(t, os.Remove(w.config), os.Symlink(w.sshConfig, w.config)) },
		"folder": func(t *testing.T, w tree) {
			do(t, os.Rename(w.git, w.app+"/old"), os.Symlink(w.ssh, w.git))
		},
		"folder above": func(t *testing.T, w tree) {
			do(t, os.Rename(w.app, w.root+"/old"), os.Symlink(w.root+"/evil", w.app), os.Mkdir(w.root+"/evil", 0o755), os.Symlink(w.ssh, w.root+"/evil/.git"))
		},
		"file, to a folder": func(t *testing.T, w tree) { do(t, os.Remove(w.config), os.Symlink(w.ssh, w.config)) },
		"file, to nothing":  func(t *testing.T, w tree) { do(t, os.Remove(w.config), os.Symlink(w.ssh+"/new", w.config)) },
	}
	for name, swap := range swaps {
		t.Run(name, func(t *testing.T) {
			w := plant(t)
			swap(t, w)
			before := listing(t, w.root)
			for _, links := range []string{pathExact, pathCheck} {
				out, err := run(w.config, "NEW", links)
				if err == nil || !strings.Contains(out, "nothing was written") || !strings.Contains(out, w.config+" is not a plain path now, it leads to ") {
					t.Errorf("%s: err %v, output %q", links, err, out)
				}
				if after := listing(t, w.root); after != before {
					t.Errorf("%s changed\n%s\nto\n%s", links, before, after)
				}
			}
		})
		t.Run(name+", while the data arrives", func(t *testing.T) {
			w := plant(t)
			ec := writeFileExec(w.config, 3, pathExact)
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			cmd := withTMPDIR(ec.Cmd, t.TempDir())
			c := exec.CommandContext(ctx, cmd[0], cmd[1:]...)
			in, err := c.StdinPipe()
			do(t, err)
			var out bytes.Buffer
			c.Stdout, c.Stderr = &out, &out
			do(t, c.Start())
			for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				if tmp, _ := filepath.Glob(w.git + "/.config.ratchet-tmp-*"); len(tmp) == 1 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the write did not start: %s", out.String())
				}
			}
			swap(t, w)
			_, err = io.WriteString(in, "NEW")
			do(t, err, in.Close())
			if err := c.Wait(); err == nil || !strings.Contains(out.String(), "nothing was written") {
				t.Errorf("err %v, output %q", err, out.String())
			}
			if s := listing(t, w.root); strings.Contains(s, "NEW") || strings.Contains(s, "ratchet-tmp") || readOrEmpty(w.sshConfig) != key {
				t.Errorf("left behind:\n%s", s)
			}
		})
	}

	t.Run("file, just after the script went down the path", func(t *testing.T) {
		const after = "\tt=./$c #"
		w := plant(t)
		ec := writeFileExec(w.config, 3, pathExact)
		cmd := slices.Clone(ec.Cmd)
		if strings.Count(cmd[6], after) != 1 {
			t.Fatal("the script has changed")
		}
		cmd[6] = strings.Replace(cmd[6], after, "rm -f config; ln -s '"+w.sshConfig+"' config\n"+after, 1)
		out, err := runAtomicWriteCmd(nil, ec, cmd, "NEW")
		if err == nil || !strings.Contains(out, "nothing was written") || readOrEmpty(w.sshConfig) != key {
			t.Errorf("err %v, output %q, content %q", err, out, readOrEmpty(w.sshConfig))
		}
	})
	// The staged file is replaced by a link, or by another file, before each step in turn.
	for _, before := range []string{"\t\tgot=$(cat", "\t\t\t\tif m=$(stat", "\n\t\tstaged \"$t1\" ||", "\t\t\tstaged \"$t\" ||"} {
		for _, links := range []string{pathExact, pathFollow} {
			for name, swap := range map[string]string{"a link": `rm -f "$x"; ln -s '%s' "$x"`, "another file": `rm -f "$x"; echo EVIL > "$x" # %s`} {
				last := strings.Contains(before, `"$t"`) // here the rename has been
				if last && links == pathFollow {
					continue
				}
				eachRunner(t, fmt.Sprintf("staged file becomes %s before %q, links %q", name, before, links), func(t *testing.T, runner func([]string)) {
					w := plant(t)
					do(t, os.Chmod(w.config, 0o755))
					ec := writeFileExec(w.config, 3, links)
					cmd := slices.Clone(ec.Cmd)
					runner(cmd)
					if strings.Count(cmd[6], before) != 1 {
						t.Fatal("the script has changed")
					}
					x := "x=$t1; "
					if last {
						x = "x=$t; "
					}
					cmd[6] = strings.Replace(cmd[6], before, "\n"+x+fmt.Sprintf(swap, w.sshConfig)+"\n"+before, 1)
					want, text := listing(t, w.root), "nothing was written"
					out, err := runAtomicWriteCmd(nil, ec, cmd, "NEW")
					if last {
						text = "it may not hold what was to be written"
					} else if after := listing(t, w.root); after != want {
						t.Errorf("changed\n%s\nto\n%s", want, after)
					}
					fi, serr := os.Stat(w.sshConfig)
					do(t, serr)
					if err == nil || !strings.Contains(out, text) || readOrEmpty(w.sshConfig) != key || fi.Mode().Perm() != 0o640 {
						t.Errorf("err %v, output %q, other file %q %v", err, out, readOrEmpty(w.sshConfig), fi.Mode())
					}
				})
			}
		}
	}
	// The same for a file that is written in place, as it has another hard link: the write goes
	// on from the open file. Never is the target emptied and left so.
	for _, before := range []string{"\t\tgot=$(cat", "\t\tif [ -e \"$t\" ]", "\t\t\tcut=\n"} {
		for name, swap := range map[string]string{"nothing": `rm -f "$t1" # %s`, "a link": `rm -f "$t1"; ln -s '%s' "$t1"`, "another file": `rm -f "$t1"; echo EVIL > "$t1" # %s`} {
			eachRunner(t, fmt.Sprintf("in place, staged file becomes %s before %q", name, before), func(t *testing.T, runner func([]string)) {
				w := plant(t)
				do(t, os.Link(w.config, w.git+"/other"))
				ec := writeFileExec(w.config, 3, pathFollow)
				cmd := slices.Clone(ec.Cmd)
				runner(cmd)
				if strings.Count(cmd[6], before) != 1 {
					t.Fatal("the script has changed")
				}
				cmd[6] = strings.Replace(cmd[6], before, fmt.Sprintf(swap, w.sshConfig)+"\n"+before, 1)
				want := strings.ReplaceAll(listing(t, w.root), old, "NEW")
				out, err := runAtomicWriteCmd(nil, ec, cmd, "NEW")
				if after := listing(t, w.root); err != nil || after != want {
					t.Errorf("err %v, output %q, now\n%s\nwant\n%s", err, out, after, want)
				}
			})
		}
	}
	eachRunner(t, "in place, the source or the target fails", func(t *testing.T, runner func([]string)) {
		for name, c := range map[string]struct{ from, to, content, says string }{
			"source cannot be read": {"$(cat <&4 | wc -c)", "$(cat <&9 | wc -c)", old, "short write"},
			"size is not known":     {"$(cat <&4 | wc -c)", "$(:)", old, "cannot size"},
			"no reading at all":     {"} 4< /proc/self/fd/3", "} 4< /proc/self/fd/77", old, "cannot open the temporary file"},
			"target does not open":  {"cat <&5; } > \"$t\"", "cat <&5; } > \"$t/x\"", old, "cannot write"},
			"breaks off":            {"cat <&5; }", "printf N; false; }", "N", "may hold only the start of the new content: all of it is in "},
			"breaks off, name gone": {"cat <&5; }", "printf N; rm -f \"$t1\"; false; }", "N", "may hold only the start of the new content"},
		} {
			w := plant(t)
			do(t, os.Link(w.config, w.git+"/other"))
			ec := writeFileExec(w.config, 3, pathFollow)
			cmd := slices.Clone(ec.Cmd)
			runner(cmd)
			if strings.Count(cmd[6], c.from) != 1 {
				t.Fatal("the script has changed")
			}
			cmd[6] = strings.Replace(cmd[6], c.from, c.to, 1)
			out, err := runAtomicWriteCmd(nil, ec, cmd, "NEW")
			if err == nil || !strings.Contains(out, c.says) || readOrEmpty(w.config) != c.content {
				t.Errorf("%s: err %v, output %q, content %q", name, err, out, readOrEmpty(w.config))
			}
			left, _ := filepath.Glob(w.git + "/.config.ratchet-tmp-*")
			if name == "breaks off" {
				if len(left) != 1 || readOrEmpty(left[0]) != "NEW" || !strings.Contains(out, left[0]) {
					t.Errorf("%s: the new content is not where %q says: %q", name, out, left)
				}
			} else if len(left) != 0 {
				t.Errorf("%s: left %q", name, left)
			}
		}
	})
	t.Run("the staged file is opened once", func(t *testing.T) {
		// What the shims of eachRunner cannot see: the shell itself opens a file.
		if s := strings.ReplaceAll(atomicWriteScript, "} 4< /proc/self/fd/3 5< /proc/self/fd/3\n", ""); strings.Contains(s, "< /proc/") || strings.Contains(s, "cat /proc/") {
			t.Error("it is opened again, which fails on gocryptfs once its name is gone")
		}
	})
	// An image without a usable stat is not taken for a file that somebody replaced.
	for name, stat := range map[string]string{"missing": "", "without -c": "#!/bin/sh\necho 'stat: unrecognized option: c' >&2\nexit 1\n", "silent": "#!/bin/sh\n"} {
		t.Run("stat "+name, func(t *testing.T) {
			bin := t.TempDir()
			for _, tool := range []string{"cat", "chmod", "dirname", "find", "mkdir", "mv", "readlink", "rm", "wc"} {
				p, err := exec.LookPath(tool)
				do(t, err, os.Symlink(p, filepath.Join(bin, tool)))
			}
			if stat != "" {
				do(t, os.WriteFile(filepath.Join(bin, "stat"), []byte(stat), 0o755))
			}
			w := plant(t)
			before := listing(t, w.root)
			for _, p := range []string{w.config, w.git + "/new"} {
				for _, links := range []string{pathExact, pathFollow} {
					ec := writeFileExec(p, 3, links)
					cmd := slices.Clone(ec.Cmd)
					cmd[2] = "PATH=" + bin
					out, err := runAtomicWriteCmd(nil, ec, cmd, "NEW")
					if err == nil || !strings.Contains(out, "cannot check the temporary file for "+p) || strings.Contains(out, "replaced") {
						t.Errorf("%s, links %q: err %v, output %q", p, links, err, out)
					}
				}
			}
			if after := listing(t, w.root); after != before {
				t.Errorf("changed\n%s\nto\n%s", before, after)
			}
		})
	}
	t.Run("no link", func(t *testing.T) {
		w := plant(t)
		out, err := run(w.config, "NEW", pathExact)
		fi, serr := os.Stat(w.config)
		do(t, serr)
		if err != nil || readOrEmpty(w.config) != "NEW" || fi.Mode().Perm() != 0o640 {
			t.Errorf("err %v, output %q, content %q, mode %v", err, out, readOrEmpty(w.config), fi.Mode())
		}
		for _, p := range []string{w.root + "/a/b c/*/-n", w.root + "/new\n/x", w.app + "/" + strings.Repeat("l", 251), w.root + "/-d/-f"} {
			before := listing(t, w.root)
			if out, err := run(p, "", pathCheck); err != nil || listing(t, w.root) != before {
				t.Errorf("check of %q: err %v, output %q", p, err, out)
			}
			if out, err := run(p, "NEW", pathExact); err != nil || readOrEmpty(p) != "NEW" {
				t.Errorf("%q: err %v, output %q", p, err, out)
			}
		}
	})
	t.Run("other hard link", func(t *testing.T) {
		w := plant(t)
		do(t, os.Remove(w.config), os.Link(w.sshConfig, w.config))
		if out, err := run(w.config, "NEW", pathExact); err != nil || readOrEmpty(w.config) != "NEW" || readOrEmpty(w.sshConfig) != key {
			t.Errorf("err %v, output %q, %q and %q", err, out, readOrEmpty(w.config), readOrEmpty(w.sshConfig))
		}
	})
	t.Run("not a file, short, read-only folder", func(t *testing.T) {
		w := plant(t)
		before := listing(t, w.root)
		if _, err := run(w.git, "NEW", pathExact); err == nil {
			t.Error("a folder was replaced")
		}
		ec := writeFileExec(w.config, 99, pathExact)
		if _, err := runAtomicWriteCmd(nil, ec, ec.Cmd, "NEW"); err == nil {
			t.Error("a short write was accepted")
		}
		if after := listing(t, w.root); after != before {
			t.Errorf("changed\n%s\nto\n%s", before, after)
		}
		if os.Geteuid() == 0 {
			return
		}
		do(t, os.Chmod(w.git, 0o555))
		defer os.Chmod(w.git, 0o755)
		if out, err := run(w.config, "NEW", pathExact); err == nil || readOrEmpty(w.config) != old {
			t.Errorf("err %v, output %q", err, out)
		}
	})
	t.Run("an ordinary write follows links", func(t *testing.T) {
		for _, name := range []string{"file", "folder"} {
			w := plant(t)
			swaps[name](t, w)
			if out, err := run(w.config, "NEW", pathFollow); err != nil || readOrEmpty(w.sshConfig) != "NEW" {
				t.Errorf("%s: err %v, output %q", name, err, out)
			}
		}
	})
}

// TestExactWriteMethods: the sandbox passes on how links are to be treated, and an exact edit
// looks at the path before it reads the file.
func TestExactWriteMethods(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod, ctx := testPod("plain"), context.Background()
	var got []string
	f.mu.Lock()
	f.streamHandler = func(cfg ExecConfig, _ io.Reader, _ io.Writer) bool {
		if n := len(cfg.Cmd); strings.Contains(strings.Join(cfg.Cmd, " "), "# ratchet-atomic-write") {
			got = append(got, cfg.Cmd[n-1])
		}
		return false
	}
	f.mu.Unlock()
	for _, c := range []struct {
		run  func() error
		want []string
	}{
		{func() error { return m.WriteFile(ctx, pod, "/workspace/a", "one") }, []string{pathFollow}},
		{func() error { return m.EditFile(ctx, pod, "/workspace/a", "one", "two") }, []string{pathFollow}},
		{func() error { return m.WriteFileExact(ctx, pod, "/workspace/a", "one") }, []string{pathExact}},
		{func() error { return m.EditFileExact(ctx, pod, "/workspace/a", "one", "two") }, []string{pathCheck, pathExact}},
	} {
		got = nil
		if err := c.run(); err != nil || !slices.Equal(got, c.want) {
			t.Errorf("links %q, want %q (%v)", got, c.want, err)
		}
	}
	if s := f.getFS("/workspace/a"); s != "two" {
		t.Errorf("content %q", s)
	}
}

// TestCheckFilePath: the gate refuses the paths that the sandbox refuses, and no others
// but /workspace itself, where only the write would fail.
func TestCheckFilePath(t *testing.T) {
	for _, p := range []string{"", " ", "a", "~/a", "~", ".", "/", "/etc/x", "/workspace", "/workspace/", "/workspace/a", "/workspace//a/", "/workspace/a/../../etc/x", "/workspace/..", "/x/../workspace/a",
		"/workspacex/a", " /workspace/a", "/workspace/a ", "/workspace/\n", "//workspace/a", "/proc/self/root/workspace/a", "/workspace/...", "/workspace/..a"} {
		_, sandbox := validatePath(p, workspaceDir)
		if gate := bashgate.CheckFilePath("write_file", p); (gate == nil) != (sandbox == nil && filepath.Clean(p) != workspaceDir) {
			t.Errorf("%q: gate %v, sandbox %v", p, gate, sandbox)
		}
	}
}
