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

// TestWriteFileLongNamesOnPodmanReal (#115 L1): WriteFile, EditFile and
// WriteFileBytesIfActive write files whose names are 250 and 255 bytes long
// (NAME_MAX) in a real Pod, as `cat >` did before the atomic write; nothing
// temporary is left in the directory.
func TestWriteFileLongNamesOnPodmanReal(t *testing.T) {
	tb := newTmuxBox(t) // skips under -short or without a runtime; prepares tmuxTestImage
	if tb.rt != "podman" {
		t.Skip("needs podman system service")
	}
	sock := startTestPodmanService(t)
	slug := "bl115-" + strconv.FormatInt(time.Now().UnixNano(), 36)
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

	for _, n := range []int{250, 255} {
		path := "/workspace/long/" + strings.Repeat("x", n-3) + ".md"
		if err := m.WriteFile(ctx, pod, path, "alpha beta\n"); err != nil {
			t.Fatalf("%d-byte name: WriteFile: %v", n, err)
		}
		if err := m.EditFile(ctx, pod, path, "beta", "gamma"); err != nil {
			t.Fatalf("%d-byte name: EditFile: %v", n, err)
		}
		if got, err := m.ReadFileBytes(ctx, pod, path, 1<<10); err != nil || string(got) != "alpha gamma\n" {
			t.Fatalf("%d-byte name: content %q, %v", n, got, err)
		}
		if ok, err := m.WriteFileBytesIfActive(ctx, pod, path, []byte("delta\n")); !ok || err != nil {
			t.Fatalf("%d-byte name: WriteFileBytesIfActive: %v, %v", n, ok, err)
		}
		if got, err := m.ReadFileBytes(ctx, pod, path, 1<<10); err != nil || string(got) != "delta\n" {
			t.Fatalf("%d-byte name: content %q, %v", n, got, err)
		}
	}
	out, err := exec.Command("podman", "exec", PodContainerName(pod), "ls", "-A", "/workspace/long").Output() // stdout only: podman may warn on stderr
	if err != nil {
		t.Fatalf("ls: %v: %s", err, out)
	}
	if strings.Contains(string(out), "ratchet-tmp") || len(strings.Fields(string(out))) != 2 {
		t.Fatalf("/workspace/long holds %q, want only the two files", out)
	}
}
