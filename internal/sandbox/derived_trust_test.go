package sandbox

import (
	"context"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestDerivedImageTrustedOnlyAfterPurgeOrOwnBuild(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	if m.derivedImageTrusted("sha256:abc") {
		t.Fatal("a derived image counted as current before the purge was recorded")
	}
	f.mu.Lock()
	f.images["ratchet-pod-img-x:latest"] = true
	f.mu.Unlock()
	m.noteDerivedBuilt(context.Background(), "ratchet-pod-img-x:latest")
	insp, err := m.docker.InspectImage(context.Background(), "ratchet-pod-img-x:latest")
	if err != nil {
		t.Fatalf("InspectImage: %v", err)
	}
	if !m.derivedImageTrusted(insp.ID) {
		t.Fatal("an image this process built is not trusted")
	}
	if m.derivedImageTrusted("sha256:other") {
		t.Fatal("an image this process did not build is trusted")
	}
	m.SetDerivedPodImagesPurged()
	if !m.derivedImageTrusted("sha256:other") {
		t.Fatal("after the purge, a derived image is not trusted")
	}
}

// N1: a legacy derived image FROM a tenant base that forged the operator
// base's labels and added only metadata (no layer) passes the label, ID and
// layer checks. Until the purge is recorded it is rebuilt all the same; an
// image this process built is reused; after the purge a derived image built
// by an earlier process is reused again.
func TestEnsureRebuildsUntrustedDerivedImageUntilPurged(t *testing.T) {
	mgr, fd := newTestManager(t, "ratchet-sandbox:latest", nil)
	ctx := context.Background()
	base := "ratchet-sandbox:latest"
	pod := testPod("metaforged")
	pod.ExtraPackages = []string{"jq"}
	tag := PodCustomImageName(pod)
	fd.mu.Lock()
	forged := map[string]string{
		labelDerivedBaseImage:   base,
		labelDerivedBaseImageID: fd.fakeImageIDLocked(base),
	}
	fd.images[tag] = true
	baseLayers := append([]string(nil), fd.fakeImageLayersLocked(base)...)
	fd.setFakeImageLocked(tag, "metadata-only-forged", forged)
	fd.imageLayers[tag] = append(baseLayers, "layer-apt")
	fd.mu.Unlock()
	forgedID := fd.imageID(tag)

	builds := fd.builds()
	if err := mgr.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if fd.builds() != builds+1 {
		t.Fatalf("legacy derived image reused before the purge (builds %d -> %d)", builds, fd.builds())
	}
	if c := fd.getContainer(PodContainerName(pod)); c == nil || c.imageID == forgedID {
		t.Fatalf("container on the legacy image: %+v", c)
	}
	// Built by this process: current, no further build.
	if err := mgr.EnsurePodResources(ctx, pod); err != nil || fd.builds() != builds+1 {
		t.Fatalf("own build not reused: err=%v builds %d -> %d", err, builds, fd.builds())
	}

	// A new process: not trusted until the purge is recorded...
	m2 := restartedManager(t, mgr)
	if ok := mustDerivedCurrent(t, m2, pod, base); ok {
		t.Fatal("a derived image built by another process counted as current before the purge")
	}
	m2.SetDerivedPodImagesPurged()
	if ok := mustDerivedCurrent(t, m2, pod, base); !ok {
		t.Fatal("after the purge, a valid derived image is not current")
	}
}

func mustDerivedCurrent(t *testing.T, m *SandboxManager, pod model.Pod, base string) bool {
	t.Helper()
	_, ok, err := m.derivedImageCurrent(context.Background(), pod, base)
	if err != nil {
		t.Fatalf("derivedImageCurrent: %v", err)
	}
	return ok
}
