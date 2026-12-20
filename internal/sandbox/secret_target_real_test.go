package sandbox

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestSecretTargetOnPodmanReal (#122): in a real Pod, the secret preflight
// classifies an existing regular file as FILE (so a secret can overwrite it,
// which then lands with mode 0600) instead of refusing it as a non-directory
// parent component, and still refuses everything it exists to refuse:
// directories, FIFOs, symlinks at dst (inside, outside or dangling), symlinked
// ancestors that leave /workspace, non-directory and dangling-symlink
// ancestors, and unwritable parents.
func TestSecretTargetOnPodmanReal(t *testing.T) {
	m, pod := newSecretRealPod(t, "bl122")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	// Boot the Pod, then lay out the fixtures as the sandbox user.
	if err := m.WriteFile(ctx, pod, "/workspace/token.txt", "old\n"); err != nil {
		t.Fatal(err)
	}
	setup := `set -e
cd /workspace
mkdir -p dir ro
echo keep > ro/file
chmod 0555 ro
mkfifo fifo
ln -s token.txt link-in
ln -s /etc/passwd link-out
ln -s nowhere link-dangling
ln -s dir link-dir
ln -s /etc esc
ln -s gone dangling-parent
mkdir -p .ratchet 2>/dev/null || true
ln -s .ratchet link-ratchet-dir
ln -s .ratchet/x link-ratchet
`
	if out, err := exec.Command("podman", "exec", "--user", "1000:1000", PodContainerName(pod), "sh", "-c", setup).CombinedOutput(); err != nil {
		t.Fatalf("setup: %v: %s", err, out)
	}

	// An existing regular file: FILE, writable, its size; and a secret overwrites it.
	info, err := m.InspectSecretTarget(ctx, pod, "/workspace/token.txt")
	if err != nil {
		t.Fatalf("existing file: %v", err)
	}
	if !info.Exists || !info.IsRegular || info.IsDir || !info.Writable || info.Size != 4 {
		t.Fatalf("existing file: %+v", info)
	}
	if err := m.WriteSecretBytes(ctx, pod, "/workspace/token.txt", []byte("s3cret")); err != nil {
		t.Fatalf("overwrite: %v", err)
	}
	if got, err := m.ReadFileBytes(ctx, pod, "/workspace/token.txt", 1<<10); err != nil || string(got) != "s3cret" {
		t.Fatalf("overwrite content %q, %v", got, err)
	}
	if out, err := exec.Command("podman", "exec", PodContainerName(pod), "stat", "-c", "%a", "/workspace/token.txt").Output(); err != nil || strings.TrimSpace(string(out)) != "600" {
		t.Fatalf("overwrite mode %q, %v", out, err)
	}

	// A missing file, nested under missing directories: MISSING, writable.
	info, err = m.InspectSecretTarget(ctx, pod, "/workspace/a/b/new.txt")
	if err != nil || info.Exists || !info.Writable {
		t.Fatalf("missing: %+v, %v", info, err)
	}

	// A file in an unwritable directory: FILE but not writable.
	info, err = m.InspectSecretTarget(ctx, pod, "/workspace/ro/file")
	if err != nil || !info.IsRegular || info.Writable {
		t.Fatalf("read-only parent file: %+v, %v", info, err)
	}

	// Kinds the callers refuse (Exists and not IsRegular, or IsDir).
	for _, tc := range []struct {
		path string
		dir  bool
	}{
		{"/workspace/dir", true},
		{"/workspace/link-dir", true},
		{"/workspace/fifo", false},
		{"/workspace/link-in", false},
		{"/workspace/link-dangling", false},
	} {
		info, err := m.InspectSecretTarget(ctx, pod, tc.path)
		if err != nil {
			t.Fatalf("%s: %v", tc.path, err)
		}
		if !info.Exists || info.IsRegular || info.IsDir != tc.dir || info.Writable {
			t.Fatalf("%s: %+v, want refused kind (dir=%v)", tc.path, info, tc.dir)
		}
	}

	// Errors: escapes (43), non-directory ancestors (44), unwritable parent (45).
	for _, tc := range []struct{ path, want string }{
		{"/workspace/link-out", "outside /workspace"},
		{"/workspace/esc/passwd", "outside /workspace"},
		{"/workspace/esc/new", "outside /workspace"},
		{"/workspace/token.txt/x", "is an existing non-directory"},
		{"/workspace/token.txt/x/y", "is an existing non-directory"},
		{"/workspace/fifo/x", "is an existing non-directory"},
		{"/workspace/dangling-parent/x", "is an existing non-directory"},
		{"/workspace/ro/new", "is not writable"},
		{"/workspace/link-ratchet", "outside /workspace"},
		{"/workspace/link-ratchet-dir", "outside /workspace"},
		{"/workspace/link-ratchet-dir/x", "outside /workspace"},
	} {
		info, err := m.InspectSecretTarget(ctx, pod, tc.path)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: %+v, %v; want error containing %q", tc.path, info, err, tc.want)
		}
	}

	// WriteSecretBytes refuses on its own (43), whatever the preflight said:
	// a symlink at dst is not written through, and a directory that resolves
	// into /workspace/.ratchet or out of /workspace is refused.
	for _, tc := range []struct{ path, want string }{
		{"/workspace/link-in", "refusing to overwrite symlink"},
		{"/workspace/link-dangling", "refusing to overwrite symlink"},
		{"/workspace/link-ratchet", "refusing to overwrite symlink"},
		{"/workspace/link-ratchet-dir/x", "reserved .ratchet path"},
		{"/workspace/esc/x", "path escapes /workspace"},
	} {
		err := m.WriteSecretBytes(ctx, pod, tc.path, []byte("nope"))
		if err == nil || !strings.Contains(err.Error(), "secret write rejected") || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("write %s: %v; want 43 %q", tc.path, err, tc.want)
		}
	}
	if got, err := m.ReadFileBytes(ctx, pod, "/workspace/token.txt", 1<<10); err != nil || string(got) != "s3cret" {
		t.Fatalf("symlink target after refused write: %q, %v", got, err)
	}
	if out, _ := exec.Command("podman", "exec", PodContainerName(pod), "sh", "-c", "cat /workspace/nowhere /workspace/.ratchet/x 2>/dev/null; ls -A /workspace | grep ratchet-secret").Output(); len(out) != 0 {
		t.Fatalf("refused writes left %q", out)
	}
}

// newSecretRealPod returns a manager on a private Podman service and an
// offline Pod named after tag, removed (container, network, volume) at
// cleanup. It skips under -short or without Podman.
func newSecretRealPod(t *testing.T, tag string) (*SandboxManager, model.Pod) {
	t.Helper()
	tb := newTmuxBox(t) // skips under -short or without a runtime; prepares tmuxTestImage
	if tb.rt != "podman" {
		t.Skip("needs podman system service")
	}
	sock := startTestPodmanService(t)
	slug := tag + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	pod := model.Pod{ID: "pod-" + slug, Slug: slug, EgressPolicy: &model.PodEgressPolicy{Mode: model.EgressModeOffline}}
	m, err := NewManager(config.Config{DockerHost: "unix://" + sock, SandboxImage: strings.TrimPrefix(tmuxTestImage, "localhost/")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = exec.Command("podman", "rm", "-f", "-t", "0", PodContainerName(pod)).Run()
		_ = exec.Command("podman", "network", "rm", "-f", PodNetworkName(pod)).Run()
		_ = exec.Command("podman", "volume", "rm", "-f", PodVolumeName(pod)).Run()
		m.docker.transport.CloseIdleConnections()
	})
	return m, pod
}

// TestSecretWriteSwapRaceOnPodmanReal (#123): while the sandbox user swaps
// dst between a regular file and a symlink to a directory outside /workspace,
// and dst's directory between a real directory and such a symlink, hundreds
// of secret writes land nothing outside /workspace. Before mv -T and the held
// working directory, about one write in five landed in the outside directory.
// The dir-swap writes use a fresh name each time (d/t-N), so every leak is a
// separate entry in /tmp/evil2: with a fixed name, leaks that completed their
// rename through the symlink overwrote one another and counted as one.
func TestSecretWriteSwapRaceOnPodmanReal(t *testing.T) {
	m, pod := newSecretRealPod(t, "bl123")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	name := PodContainerName(pod)

	if err := m.WriteFile(ctx, pod, "/workspace/race/seed", "x\n"); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("podman", "exec", "--user", "1000:1000", name, "sh", "-c",
		"mkdir -p /tmp/evil /tmp/evil2 && rm -f /tmp/stop-swap").CombinedOutput(); err != nil {
		t.Fatalf("setup: %v: %s", err, out)
	}
	swappers := map[string]string{
		// dst: a regular file, then a symlink to an outside directory.
		"dst": `cd /workspace/race; while [ ! -e /tmp/stop-swap ]; do rm -f t; ln -s /tmp/evil t; rm -f t; : > t; done`,
		// dst's directory: a real directory, then a symlink to an outside one.
		// Each phase dwells a little so some writes also complete in the real
		// directory and the dst swapper keeps the CPU.
		"dir": `cd /workspace; while [ ! -e /tmp/stop-swap ]; do rm -rf d; mkdir d; sleep 0.005; rm -rf d; ln -s /tmp/evil2 d; sleep 0.005; done`,
	}
	for k, script := range swappers {
		if out, err := exec.Command("podman", "exec", "-d", "--user", "1000:1000", name, "sh", "-c", script).CombinedOutput(); err != nil {
			t.Fatalf("start %s swapper: %v: %s", k, err, out)
		}
	}
	t.Cleanup(func() { _ = exec.Command("podman", "exec", name, "touch", "/tmp/stop-swap").Run() })

	const n = 150
	ok := map[string]int{}
	for i := 0; i < n; i++ {
		if err := m.WriteSecretBytes(ctx, pod, "/workspace/race/t", []byte("SECRET-bl123")); err == nil {
			ok["dst"]++
		}
		if err := m.WriteSecretBytes(ctx, pod, "/workspace/d/t-"+strconv.Itoa(i), []byte("SECRET-bl123")); err == nil {
			ok["dir"]++
		}
	}
	if out, err := exec.Command("podman", "exec", name, "touch", "/tmp/stop-swap").CombinedOutput(); err != nil {
		t.Fatalf("stop swappers: %v: %s", err, out)
	}
	out, err := exec.Command("podman", "exec", name, "sh", "-c",
		"find /tmp/evil -mindepth 1 | wc -l; find /tmp/evil2 -mindepth 1 | wc -l; grep -rl SECRET-bl123 /tmp 2>/dev/null | wc -l").Output()
	if err != nil {
		t.Fatalf("count: %v: %s", err, out)
	}
	f := strings.Fields(string(out))
	if len(f) != 3 {
		t.Fatalf("count output %q", out)
	}
	t.Logf("writes per target %d, ok %v; entries in /tmp/evil (dst swap) %s, in /tmp/evil2 (dir swap) %s; files under /tmp holding the secret %s", n, ok, f[0], f[1], f[2])
	if f[0] != "0" || f[1] != "0" || f[2] != "0" {
		t.Fatalf("secret landed outside /workspace: dst swap %s, dir swap %s, /tmp files with secret %s", f[0], f[1], f[2])
	}
	if ok["dst"] == 0 || ok["dir"] == 0 {
		t.Fatalf("no write succeeded under the race (%v): the test proves nothing", ok)
	}
}

// TestSecretWriteModeUnderDefaultACLOnPodmanReal (#123 F1): a default ACL on
// the target directory (set by the sandbox user, here with perl's setxattr
// syscall since the image has no setfacl) overrides umask for new files, so
// the secret is chmodded 0600 explicitly, before any byte is written: a new
// file and an overwrite both land 0600.
func TestSecretWriteModeUnderDefaultACLOnPodmanReal(t *testing.T) {
	m, pod := newSecretRealPod(t, "bl123")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	name := PodContainerName(pod)

	if err := m.WriteFile(ctx, pod, "/workspace/acl/old", "old\n"); err != nil {
		t.Fatal(err)
	}
	// system.posix_acl_default = u::rwx g::r o::r (version 2, three entries).
	setACL := `use POSIX; my $nr = (POSIX::uname())[4] eq "aarch64" ? 5 : 188;
my $v = pack("V", 2) . pack("vvV", 1, 7, 0xffffffff) . pack("vvV", 4, 4, 0xffffffff) . pack("vvV", 0x20, 4, 0xffffffff);
my ($p, $n) = ("/workspace/acl", "system.posix_acl_default");
syscall($nr, $p, $n, $v, length($v), 0) == 0 or die "setxattr: $!\n";`
	if out, err := exec.Command("podman", "exec", "--user", "1000:1000", name, "perl", "-e", setACL).CombinedOutput(); err != nil {
		t.Fatalf("set default ACL: %v: %s", err, out)
	}
	// Control: under umask 077 a plain new file still gets the ACL's 0644.
	out, err := exec.Command("podman", "exec", "--user", "1000:1000", name, "sh", "-c",
		"umask 077; : > /workspace/acl/plain; stat -c %a /workspace/acl/plain").Output()
	if err != nil {
		t.Fatalf("control: %v: %s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "644" {
		t.Skipf("default ACL not in effect on this volume (plain file mode %s)", got)
	}

	for _, p := range []string{"/workspace/acl/old", "/workspace/acl/new"} {
		if err := m.WriteSecretBytes(ctx, pod, p, []byte("SECRET-acl")); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
		out, err := exec.Command("podman", "exec", name, "stat", "-c", "%a", p).Output()
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		if got := strings.TrimSpace(string(out)); got != "600" {
			t.Fatalf("%s mode %s under a default ACL, want 600", p, got)
		}
	}
}
