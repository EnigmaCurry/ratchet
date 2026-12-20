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
	tb := newTmuxBox(t) // skips under -short or without a runtime; prepares tmuxTestImage
	if tb.rt != "podman" {
		t.Skip("needs podman system service")
	}
	sock := startTestPodmanService(t)
	slug := "bl122-" + strconv.FormatInt(time.Now().UnixNano(), 36)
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
	} {
		info, err := m.InspectSecretTarget(ctx, pod, tc.path)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: %+v, %v; want error containing %q", tc.path, info, err, tc.want)
		}
	}
}
