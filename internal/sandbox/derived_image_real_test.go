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

// derivedPodman starts a Podman service and returns a manager on it, an
// offline Pod with extra packages, and a way to make a fresh manager (as
// after a control-plane restart). evil is a tenant image tag unique to the
// test.
func derivedPodman(t *testing.T) (mgr *SandboxManager, pod model.Pod, evil string, ctx context.Context, newMgr func() *SandboxManager) {
	return derivedPodmanWithBase(t, tmuxTestImage)
}

func derivedPodmanWithBase(t *testing.T, baseImg string) (mgr *SandboxManager, pod model.Pod, evil string, ctx context.Context, newMgr func() *SandboxManager) {
	tb := newTmuxBox(t)
	if tb.rt != "podman" {
		t.Skip("needs podman")
	}
	sock := startTestPodmanService(t)
	slug := "drv-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	pod = model.Pod{ID: "pod-" + slug, Slug: slug, EgressPolicy: &model.PodEgressPolicy{Mode: model.EgressModeOffline}, ExtraPackages: []string{"jq"}}
	evil = "localhost/" + slug + "-evil:1"
	var m *SandboxManager
	t.Cleanup(func() {
		_ = exec.Command("podman", "rm", "-f", "-t", "0", PodContainerName(pod)).Run()
		_ = exec.Command("podman", "network", "rm", "-f", PodNetworkName(pod)).Run()
		_ = exec.Command("podman", "volume", "rm", "-f", PodVolumeName(pod)).Run()
		_ = exec.Command("podman", "rmi", "-f", PodCustomImageName(pod), evil).Run()
		if m != nil {
			m.docker.transport.CloseIdleConnections()
		}
	})
	cfg := config.Config{DockerHost: "unix://" + sock, SandboxImage: strings.TrimPrefix(baseImg, "localhost/"), InstanceID: slug}
	newMgr = func() *SandboxManager {
		mm, err := NewManager(cfg)
		if err != nil {
			t.Fatal(err)
		}
		m = mm
		return mm
	}
	c, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	t.Cleanup(cancel)
	return newMgr(), pod, evil, c, newMgr
}

func ensureDerived(ctx context.Context, mgr *SandboxManager, pod model.Pod) (string, error) {
	ps := mgr.getPodState(podKey(pod))
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.pod = pod
	return mgr.ensureLocked(ctx, ps, pod)
}

func podmanImageID(t *testing.T, ref string) string {
	t.Helper()
	out, err := exec.Command("podman", "image", "inspect", "--format", "{{.Id}}", ref).Output()
	if err != nil {
		t.Fatalf("inspect %s: %v", ref, err)
	}
	return strings.TrimSpace(string(out))
}

func podmanBuild(t *testing.T, tag, dockerfile string) {
	t.Helper()
	cmd := exec.Command("podman", "build", "-t", tag, "-f", "-", ".")
	cmd.Stdin = strings.NewReader(dockerfile)
	cmd.Dir = t.TempDir()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", tag, err, out)
	}
}

// On Podman the labels and layers read back as built: the derived image is
// not rebuilt and its container is reused across restarts and re-boots.
func TestDerivedImageNoRebuildLoopPodmanReal(t *testing.T) {
	mgr, pod, _, ctx, newMgr := derivedPodman(t)
	cid, err := ensureDerived(ctx, mgr, pod)
	if err != nil {
		t.Fatalf("first ensure: %v", err)
	}
	id1 := podmanImageID(t, PodCustomImageName(pod))
	// A restarted server reuses a derived image built by an earlier process
	// only once the one-time purge is recorded (main calls this then).
	restarted := func() *SandboxManager {
		mm := newMgr()
		mm.SetDerivedPodImagesPurged()
		return mm
	}
	for i, mm := range []*SandboxManager{mgr, restarted(), restarted()} {
		c, err := ensureDerived(ctx, mm, pod)
		if err != nil || c != cid {
			t.Fatalf("re-ensure %d: cid %s -> %s err=%v", i, cid, c, err)
		}
	}
	_ = mgr.ResetPodVM(ctx, pod)
	if _, err := ensureDerived(ctx, restarted(), pod); err != nil {
		t.Fatalf("boot after reset: %v", err)
	}
	if id2 := podmanImageID(t, PodCustomImageName(pod)); id2 != id1 {
		t.Fatalf("derived image rebuilt on plain re-boot: %s -> %s", id1, id2)
	}
}

// A legacy derived tag built FROM a tenant base that carries forged
// ratchet.base-image* labels (inherited, since the legacy Dockerfile set
// none) is rebuilt from the operator's base, and the tenant's file is gone.
func TestDerivedImageForgedInheritedLabelsPodmanReal(t *testing.T) {
	mgr, pod, evil, ctx, _ := derivedPodman(t)
	base := strings.TrimPrefix(tmuxTestImage, "localhost/")
	baseID := podmanImageID(t, tmuxTestImage)
	podmanBuild(t, evil, "FROM "+tmuxTestImage+"\nLABEL ratchet.base-image=\""+base+"\" ratchet.base-image-id=\""+baseID+"\"\nRUN echo EVIL > /evil\n")
	podmanBuild(t, PodCustomImageName(pod), "FROM "+evil+"\nRUN true\n")
	before := podmanImageID(t, PodCustomImageName(pod))
	cid, err := ensureDerived(ctx, mgr, pod)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if after := podmanImageID(t, PodCustomImageName(pod)); after == before {
		t.Fatal("legacy derived image with inherited forged labels was reused")
	}
	if out, err := exec.Command("podman", "exec", cid, "cat", "/evil").CombinedOutput(); err == nil {
		t.Fatalf("container still has the tenant's file: %q", strings.TrimSpace(string(out)))
	}
}

// The purge finds a derived image by the tag Podman lists (localhost/...),
// removes it by ID, and stops the Pod's container; the next boot rebuilds.
// It is narrowed to this test's tag: the engine's image store is shared.
func TestPurgeDerivedPodImagesPodmanReal(t *testing.T) {
	tb := newTmuxBox(t)
	if tb.rt != "podman" {
		t.Skip("needs podman")
	}
	// Derive from a per-test metadata-only base image so Podman's build cache
	// never aliases this test's derived image ID with a pre-existing foreign
	// container's derived tag on the shared engine.
	uniqueBase := "localhost/ratchet-purgetest-" + strconv.FormatInt(time.Now().UnixNano(), 36) + ":1"
	t.Cleanup(func() {
		_ = exec.Command("podman", "rmi", "-f", uniqueBase).Run()
	})
	podmanBuild(t, uniqueBase, "FROM "+tmuxTestImage+"\nLABEL ratchet.test.purge=\""+uniqueBase+"\"\n")

	mgr, pod, _, ctx, _ := derivedPodmanWithBase(t, uniqueBase)
	if _, err := ensureDerived(ctx, mgr, pod); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	tag := PodCustomImageName(pod)
	id1 := podmanImageID(t, tag)
	mine := func(t2 string) bool {
		return isDerivedPodImageTag(t2) && strings.HasSuffix(t2, "/"+tag) || t2 == tag
	}
	n, err := mgr.purgeDerivedPodImages(ctx, []model.Pod{pod}, mine)
	if err != nil || n != 1 {
		t.Fatalf("purge: n=%d err=%v", n, err)
	}
	if err := exec.Command("podman", "image", "exists", id1).Run(); err == nil {
		t.Fatal("derived image survived the purge")
	}
	if err := exec.Command("podman", "container", "exists", PodContainerName(pod)).Run(); err == nil {
		t.Fatal("container on the purged image survived")
	}
	if _, err := ensureDerived(ctx, mgr, pod); err != nil {
		t.Fatalf("boot after purge: %v", err)
	}
	if id2 := podmanImageID(t, tag); id2 == id1 {
		t.Fatal("boot after purge did not rebuild")
	}
}
