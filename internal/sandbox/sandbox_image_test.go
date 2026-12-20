package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// A custom base image no admin set or approved is refused at boot whatever
// the database says: nothing is pulled, built or created, and a container
// already running for the Pod is torn down.
func TestEnsureRefusesQuarantinedSandboxImage(t *testing.T) {
	mgr, fd := newTestManager(t, "ratchet-sandbox:latest", nil)
	ctx := context.Background()

	pod := testPod("quar")
	// Start it on the default image first, as an old install would have.
	if err := mgr.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("boot default: %v", err)
	}
	if fd.getContainer(PodContainerName(pod)) == nil {
		t.Fatal("default boot created no container")
	}

	// Someone edits the row to a custom image with no approving admin.
	pod.SandboxImage = "attacker/img:1"
	fd.mu.Lock()
	fd.pulledImages = nil
	builds := fd.buildCount
	fd.mu.Unlock()
	err := mgr.EnsurePodResources(ctx, pod)
	if !errors.Is(err, model.ErrPodImageNotApproved) {
		t.Fatalf("ensure quarantined: err=%v, want ErrPodImageNotApproved", err)
	}
	if c := fd.getContainer(PodContainerName(pod)); c != nil {
		t.Fatalf("running container from before was not torn down: %+v", c.image)
	}
	fd.mu.Lock()
	pulled := append([]string(nil), fd.pulledImages...)
	builtAfter := fd.buildCount
	fd.mu.Unlock()
	if len(pulled) != 0 || builtAfter != builds {
		t.Fatalf("quarantined image touched the engine: pulled=%v builds %d->%d", pulled, builds, builtAfter)
	}
	if st := mgr.reapedStatus(pod); !st.ImageQuarantined {
		t.Fatal("status does not report the quarantine")
	}

	// Extra packages are not built on a quarantined base either.
	if _, err := mgr.BuildPodImage(ctx, pod, []string{"jq"}, nil); !errors.Is(err, model.ErrPodImageNotApproved) {
		t.Fatalf("BuildPodImage on quarantined base: %v", err)
	}

	// Approved by an admin: it boots from that image.
	fd.mu.Lock()
	fd.images["attacker/img:1"] = true
	fd.mu.Unlock()
	pod.SandboxImageSetBy = "u-admin"
	if err := mgr.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("boot approved: %v", err)
	}
	c := fd.getContainer(PodContainerName(pod))
	if c == nil || c.image != "attacker/img:1" {
		t.Fatalf("approved boot container = %+v", c)
	}
	if st := mgr.reapedStatus(pod); st.ImageQuarantined {
		t.Fatal("approved Pod reported as quarantined")
	}

	// The operator image itself, or "", never needs approval.
	for _, img := range []string{"", "ratchet-sandbox:latest"} {
		p := testPod("dflt")
		p.SandboxImage = img
		if mgr.podImageQuarantined(p) {
			t.Fatalf("image %q reported as quarantined", img)
		}
	}
}

func (f *fakeDocker) getContainer(name string) *fakeContainer {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.containers[name]
}

// restartedManager is a new SandboxManager on the same engine, as after a
// control-plane restart: it knows the Pod's container by name only.
func restartedManager(t *testing.T, m *SandboxManager) *SandboxManager {
	t.Helper()
	m2, err := NewManager(m.cfg)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	return m2
}

// After a restart (container known by name only), a quarantined Pod's
// running container is still torn down at the next ensure.
func TestEnsureQuarantinedRemovesContainerByNameAfterRestart(t *testing.T) {
	mgr, fd := newTestManager(t, "ratchet-sandbox:latest", nil)
	ctx := context.Background()
	pod := testPod("quarrestart")
	if err := mgr.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("boot: %v", err)
	}
	m2 := restartedManager(t, mgr)
	pod.SandboxImage = "attacker/img:1"
	if err := m2.EnsurePodResources(ctx, pod); !errors.Is(err, model.ErrPodImageNotApproved) {
		t.Fatalf("ensure after restart: %v", err)
	}
	if c := fd.getContainer(PodContainerName(pod)); c != nil {
		t.Fatalf("container known only by name survived: %s", c.image)
	}
}

// bootLegacyDerived boots pod with ExtraPackages on base (approved for the
// setup), so its derived image is built FROM base and a container runs it.
func bootLegacyDerived(t *testing.T, mgr *SandboxManager, fd *fakeDocker, pod model.Pod, base string) model.Pod {
	t.Helper()
	pod.ExtraPackages = []string{"jq"}
	pod.SandboxImage = base
	pod.SandboxImageSetBy = "setup"
	fd.mu.Lock()
	fd.images[base] = true
	fd.mu.Unlock()
	if err := mgr.EnsurePodResources(context.Background(), pod); err != nil {
		t.Fatalf("legacy boot: %v", err)
	}
	return pod
}

func (f *fakeDocker) builds() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.buildCount
}

func (f *fakeDocker) imageID(tag string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fakeImageIDLocked(tag)
}

// A derived image built FROM a base the Pod no longer names (an unapproved
// custom base before the row was defaulted by the migration or reset) is
// rebuilt from the current base, and a container still running it (known by
// name only, after a restart) is replaced, never reused.
func TestEnsureRebuildsDerivedImageBuiltOnAnotherBase(t *testing.T) {
	for _, restart := range []bool{false, true} {
		mgr, fd := newTestManager(t, "ratchet-sandbox:latest", nil)
		ctx := context.Background()
		pod := bootLegacyDerived(t, mgr, fd, testPod("legacy"), "attacker/img:1")
		tag := PodCustomImageName(pod)
		staleID := fd.imageID(tag)
		if c := fd.getContainer(PodContainerName(pod)); c == nil || c.imageID != staleID {
			t.Fatalf("setup: container %+v not on the derived image", c)
		}
		builds := fd.builds()

		// The row now reads "use the default", with no setter.
		pod.SandboxImage, pod.SandboxImageSetBy = "", ""
		m := mgr
		if restart {
			m = restartedManager(t, mgr)
		}
		if err := m.EnsurePodResources(ctx, pod); err != nil {
			t.Fatalf("restart=%v ensure: %v", restart, err)
		}
		if fd.builds() != builds+1 {
			t.Fatalf("restart=%v: stale derived image reused (builds %d -> %d)", restart, builds, fd.builds())
		}
		fd.mu.Lock()
		df := fd.lastDockerfile
		fd.mu.Unlock()
		if !strings.HasPrefix(df, "FROM ratchet-sandbox:latest\n") || !strings.Contains(df, `ratchet.base-image-id="`+fd.imageID("ratchet-sandbox:latest")+`"`) {
			t.Fatalf("restart=%v: rebuilt on the wrong base:\n%s", restart, df)
		}
		c := fd.getContainer(PodContainerName(pod))
		if c == nil || c.imageID == staleID || c.imageID != fd.imageID(tag) {
			t.Fatalf("restart=%v: container not recreated on the fresh build: %+v", restart, c)
		}
		// Now current: the next ensure reuses it without another build.
		cid := c.id
		if err := m.EnsurePodResources(ctx, pod); err != nil {
			t.Fatal(err)
		}
		if fd.builds() != builds+1 || fd.getContainer(PodContainerName(pod)).id != cid {
			t.Fatalf("restart=%v: a current derived image was rebuilt or its container replaced", restart)
		}
	}
}

// A derived image is rebuilt when the base tag now names another image, and
// when it carries no record of its base (built before the label existed).
func TestEnsureRebuildsDerivedImageOnBaseIDChangeOrMissingLabel(t *testing.T) {
	mgr, fd := newTestManager(t, "ratchet-sandbox:latest", nil)
	ctx := context.Background()
	pod := testPod("drift")
	pod.ExtraPackages = []string{"jq"}
	if err := mgr.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	builds := fd.builds()

	// The operator's base tag is re-pointed at a new image.
	fd.mu.Lock()
	fd.setFakeImageLocked("ratchet-sandbox:latest", "new-base", nil)
	fd.mu.Unlock()
	if err := mgr.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if fd.builds() != builds+1 {
		t.Fatalf("base ID change did not rebuild (builds %d -> %d)", builds, fd.builds())
	}

	// A legacy derived image without the label.
	fd.mu.Lock()
	fd.imageLabels[PodCustomImageName(pod)] = nil
	fd.mu.Unlock()
	if err := mgr.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if fd.builds() != builds+2 {
		t.Fatalf("unlabelled derived image was reused (builds %d -> %d)", builds, fd.builds())
	}
}

// A running container is reused only if it runs the derived image's current
// build (by image ID), not an older image under the same tag.
func TestEnsureReplacesContainerOnOlderDerivedBuild(t *testing.T) {
	mgr, fd := newTestManager(t, "ratchet-sandbox:latest", nil)
	ctx := context.Background()
	pod := testPod("rebuilt")
	pod.ExtraPackages = []string{"jq"}
	if err := mgr.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	old := fd.getContainer(PodContainerName(pod))
	if _, err := mgr.BuildPodImage(ctx, pod, pod.ExtraPackages, nil); err != nil {
		t.Fatal(err)
	}
	if err := mgr.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	c := fd.getContainer(PodContainerName(pod))
	if c == nil || c.id == old.id || c.imageID != fd.imageID(PodCustomImageName(pod)) {
		t.Fatalf("container on an older build was reused: old=%s new=%+v", old.id, c)
	}
}

// fakeImageIDLocked returns tag's image ID: the one a build or test set, else
// one derived from the tag. Caller holds f.mu.
func (f *fakeDocker) fakeImageIDLocked(tag string) string {
	if id, ok := f.imageIDs[tag]; ok {
		return id
	}
	sum := sha256.Sum256([]byte(tag))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// setFakeImageLocked gives tag a fresh image ID (from seed) and labels.
func (f *fakeDocker) setFakeImageLocked(tag, seed string, labels map[string]string) {
	if f.imageIDs == nil {
		f.imageIDs = map[string]string{}
	}
	if f.imageLabels == nil {
		f.imageLabels = map[string]map[string]string{}
	}
	if f.imageLayers == nil {
		f.imageLayers = map[string][]string{}
	}
	sum := sha256.Sum256([]byte(seed))
	f.imageIDs[tag] = "sha256:" + hex.EncodeToString(sum[:])
	f.imageLabels[tag] = labels
	delete(f.imageLayers, tag)
}

// fakeImageLayersLocked returns tag's layers: the ones a build or test set,
// else one layer named after its image ID. Caller holds f.mu.
func (f *fakeDocker) fakeImageLayersLocked(tag string) []string {
	if l, ok := f.imageLayers[tag]; ok {
		return l
	}
	return []string{"layer-" + f.fakeImageIDLocked(tag)}
}

var fakeLabelRe = regexp.MustCompile(`([A-Za-z0-9._-]+)="([^"]*)"`)

func parseFakeDockerfileLabels(dockerfile string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(dockerfile, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "LABEL ") {
			continue
		}
		for _, m := range fakeLabelRe.FindAllStringSubmatch(line, -1) {
			out[m[1]] = m[2]
		}
	}
	return out
}

// forgeLegacyDerived makes pod's derived tag look like one built before the
// labels existed, FROM a tenant base "evil/base:1" that carries forged
// ratchet.base-image* labels naming the operator's current base (so the
// derived image inherits them). The tenant base adds a layer of its own.
func forgeLegacyDerived(fd *fakeDocker, pod model.Pod, base string) {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	forged := map[string]string{
		labelDerivedBaseImage:   base,
		labelDerivedBaseImageID: fd.fakeImageIDLocked(base),
	}
	evil := "evil/base:1"
	fd.images[evil] = true
	fd.setFakeImageLocked(evil, "evil", forged)
	fd.imageLayers[evil] = append(append([]string(nil), fd.fakeImageLayersLocked(base)...), "layer-evil")
	tag := PodCustomImageName(pod)
	fd.images[tag] = true
	fd.setFakeImageLocked(tag, "legacy-derived", forged)
	fd.imageLayers[tag] = append(append([]string(nil), fd.imageLayers[evil]...), "layer-apt")
}

// A legacy derived image whose inherited labels forge the current base (and
// its ID) is still rebuilt: its layers are not the base's plus one.
func TestEnsureRebuildsDerivedImageWithForgedInheritedLabels(t *testing.T) {
	mgr, fd := newTestManager(t, "ratchet-sandbox:latest", nil)
	ctx := context.Background()
	pod := testPod("forged")
	pod.ExtraPackages = []string{"jq"}
	forgeLegacyDerived(fd, pod, "ratchet-sandbox:latest")
	forgedID := fd.imageID(PodCustomImageName(pod))
	builds := fd.builds()
	if err := mgr.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if fd.builds() != builds+1 {
		t.Fatalf("derived image with forged inherited labels was reused (builds %d -> %d)", builds, fd.builds())
	}
	c := fd.getContainer(PodContainerName(pod))
	if c == nil || c.imageID == forgedID || c.imageID != fd.imageID(PodCustomImageName(pod)) {
		t.Fatalf("container not on the rebuilt image: %+v", c)
	}
	fd.mu.Lock()
	layers := fd.fakeImageLayersLocked(PodCustomImageName(pod))
	fd.mu.Unlock()
	for _, l := range layers {
		if l == "layer-evil" {
			t.Fatalf("rebuilt image still carries the tenant layer: %v", layers)
		}
	}
	// The rebuild is current: no further build.
	if err := mgr.EnsurePodResources(ctx, pod); err != nil || fd.builds() != builds+1 {
		t.Fatalf("rebuilt image not reused: err=%v builds %d -> %d", err, builds, fd.builds())
	}
}

// After a rebuild the image is checked again: one that still does not record
// its base (an engine that drops labels) fails the boot rather than looping
// or running an unverified image.
func TestEnsureFailsWhenRebuiltDerivedImageDoesNotRecordBase(t *testing.T) {
	mgr, fd := newTestManager(t, "ratchet-sandbox:latest", nil)
	fd.mu.Lock()
	fd.buildNoLabels = true
	fd.mu.Unlock()
	pod := testPod("nolabel")
	pod.ExtraPackages = []string{"jq"}
	err := mgr.EnsurePodResources(context.Background(), pod)
	if err == nil || !strings.Contains(err.Error(), "does not record base") {
		t.Fatalf("ensure err = %v, want the re-check failure", err)
	}
	if c := fd.getContainer(PodContainerName(pod)); c != nil {
		t.Fatalf("container started on an unverified image: %+v", c)
	}
	if fd.builds() != 1 {
		t.Fatalf("builds = %d, want exactly one (no rebuild loop)", fd.builds())
	}
}

func TestDerivedLayersOnBase(t *testing.T) {
	cases := []struct {
		base, derived []string
		want          bool
	}{
		{[]string{"a", "b"}, []string{"a", "b", "c"}, true},
		{nil, nil, true},
		{[]string{"a", "b"}, []string{"a", "b", "x", "c"}, false},
		{[]string{"a", "b"}, []string{"a", "b"}, false},
		{[]string{"a", "b"}, []string{"a", "x", "c"}, false},
		{nil, []string{"c"}, false},
		{[]string{"a"}, nil, false},
	}
	for _, c := range cases {
		if got := derivedLayersOnBase(c.base, c.derived); got != c.want {
			t.Errorf("derivedLayersOnBase(%v, %v) = %v, want %v", c.base, c.derived, got, c.want)
		}
	}
}

func TestIsDerivedPodImageTag(t *testing.T) {
	for tag, want := range map[string]bool{
		"ratchet-pod-img-a-0123:latest":           true,
		"localhost/ratchet-pod-img-a-0123:latest": true,
		"ratchet-pod-img-a-0123":                  true,
		"localhost:5000/ratchet-pod-img-a:1":      true,
		"ratchet-sandbox:latest":                  false,
		"ratchet-pod-img-evil/base:1":             false,
		"evil/ratchet-pod-img:1":                  false,
		"localhost:5000/other:ratchet-pod-img-":   false,
	} {
		if got := isDerivedPodImageTag(tag); got != want {
			t.Errorf("isDerivedPodImageTag(%q) = %v, want %v", tag, got, want)
		}
	}
}

// The one-shot purge removes every derived per-Pod image (also one no Pod in
// the store names) and stops the containers running one; other images and
// containers are left alone, and the next boot rebuilds from the base.
func TestPurgeDerivedPodImages(t *testing.T) {
	mgr, fd := newTestManager(t, "ratchet-sandbox:latest", nil)
	ctx := context.Background()
	withPkgs := testPod("purgea")
	withPkgs.ExtraPackages = []string{"jq"}
	plain := testPod("purgeb")
	if err := mgr.EnsurePodResources(ctx, withPkgs); err != nil {
		t.Fatal(err)
	}
	if err := mgr.EnsurePodResources(ctx, plain); err != nil {
		t.Fatal(err)
	}
	orphan := "localhost/ratchet-pod-img-gone-0000:latest"
	fd.mu.Lock()
	fd.images[orphan] = true
	fd.images["tenant/keep:1"] = true
	fd.mu.Unlock()
	plainCID := fd.getContainer(PodContainerName(plain)).id

	n, err := mgr.PurgeDerivedPodImages(ctx, []model.Pod{withPkgs, plain})
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("removed %d images, want 2", n)
	}
	fd.mu.Lock()
	left := map[string]bool{}
	for tag, ok := range fd.images {
		if ok {
			left[tag] = true
		}
	}
	fd.mu.Unlock()
	if left[PodCustomImageName(withPkgs)] || left[orphan] {
		t.Fatalf("derived image survived the purge: %v", left)
	}
	if !left["ratchet-sandbox:latest"] || !left["tenant/keep:1"] {
		t.Fatalf("purge removed a non-derived image: %v", left)
	}
	if c := fd.getContainer(PodContainerName(withPkgs)); c != nil {
		t.Fatalf("container on a purged image survived: %+v", c)
	}
	if c := fd.getContainer(PodContainerName(plain)); c == nil || c.id != plainCID {
		t.Fatal("purge touched a container on the base image")
	}
	builds := fd.builds()
	if err := mgr.EnsurePodResources(ctx, withPkgs); err != nil {
		t.Fatal(err)
	}
	if fd.builds() != builds+1 {
		t.Fatal("boot after purge did not rebuild the derived image")
	}
	// A second call would take the fresh build too (it is not selective,
	// which is why cmd/ratchet runs it once, behind a store marker).
	if n, err := mgr.PurgeDerivedPodImages(ctx, nil); err != nil || n != 1 {
		t.Fatalf("second purge: n=%d err=%v (want the fresh rebuild only)", n, err)
	}
}
