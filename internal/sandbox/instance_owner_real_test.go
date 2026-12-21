package sandbox

import (
	"context"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestOtherInstanceRefusedOnPodmanReal (backlog #135): on a real Podman
// engine, a manager of another instance refuses the Pod resources this one
// made (the volume's label is read back from the engine), removes nothing,
// and this instance still reuses its running container. Skipped under
// -short or without Podman.
func TestOtherInstanceRefusedOnPodmanReal(t *testing.T) {
	if testing.Short() {
		t.Skip("real Podman test skipped with -short")
	}
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skip("needs podman")
	}
	img := cleanExecTestImage(t)
	sock := startTestPodmanService(t)
	slug := "bl135-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	pod := model.Pod{ID: "pod-" + slug, Slug: slug, EgressPolicy: &model.PodEgressPolicy{Mode: model.EgressModeOffline}}
	newMgr := func(id string) *SandboxManager {
		m, err := NewManager(config.Config{DockerHost: "unix://" + sock, SandboxImage: strings.TrimPrefix(img, "localhost/"), InstanceID: id})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m.docker.transport.CloseIdleConnections)
		return m
	}
	t.Cleanup(func() { removeRealPod(pod) })
	a, b := newMgr("inst-a"), newMgr("inst-b")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := a.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("boot as inst-a: %v", err)
	}
	cid := a.getPodState(podKey(pod)).containerID

	err := b.EnsurePodResources(ctx, pod)
	if !errors.Is(err, ErrForeignInstance) || !strings.Contains(err.Error(), PodVolumeName(pod)) || !strings.Contains(err.Error(), `"inst-a"`) || !strings.Contains(err.Error(), `"inst-b"`) {
		t.Fatalf("ensure as inst-b: err = %v, want ErrForeignInstance naming the volume and both ids", err)
	}
	t.Logf("inst-b refused: %v", err)
	if err := b.RemovePodResources(ctx, pod, true); err != nil {
		t.Fatalf("RemovePodResources as inst-b: %v", err)
	}
	for _, args := range [][]string{
		{"container", "exists", PodContainerName(pod)},
		{"network", "exists", PodNetworkName(pod)},
		{"volume", "exists", PodVolumeName(pod)},
	} {
		if out, err := exec.Command("podman", append([]string{"--url", "unix://" + sock}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("after inst-b: podman %v: %v %s", args, err, out)
		}
	}
	if err := a.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("ensure as inst-a again: %v", err)
	}
	if got := a.getPodState(podKey(pod)).containerID; got != cid {
		t.Fatalf("inst-a did not reuse its container: %q -> %q", cid, got)
	}
}
