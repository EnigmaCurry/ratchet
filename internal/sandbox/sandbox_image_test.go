package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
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

// A Pod whose extra packages the base has already starts: the engine adds no
// layer for an apt RUN that changes nothing. An image with as many layers that
// are not all the base's is still refused, whatever its labels say.
func TestEnsureWithPackagesTheBaseHas(t *testing.T) {
	const base = "ratchet-sandbox:latest"
	mgr, fd := newTestManager(t, base, nil)
	fd.mu.Lock()
	fd.imageLayers = map[string][]string{base: {"layer-os", "layer-tools"}}
	fd.buildNoLayer = true
	fd.mu.Unlock()
	ctx := context.Background()
	pod := testPod("has-it")
	pod.ExtraPackages = []string{"jq"}
	tag := PodCustomImageName(pod)
	for range 2 {
		if err := mgr.EnsurePodResources(ctx, pod); err != nil {
			t.Fatal(err)
		}
	}
	if c := fd.getContainer(PodContainerName(pod)); c == nil || c.imageID != fd.imageID(tag) || fd.builds() != 1 {
		t.Fatalf("container %+v after %d builds", c, fd.builds())
	}

	// Its labels are those of a good image, and this process built it: only the
	// layers tell.
	for _, layers := range [][]string{{"layer-os", "layer-evil"}, {"layer-evil", "layer-tools"}, {"layer-os"}, {"layer-os", "layer-tools", "layer-evil", "layer-apt"}} {
		fd.mu.Lock()
		fd.imageLayers[tag] = layers
		fd.mu.Unlock()
		if _, ok, err := mgr.derivedImageCurrent(ctx, pod, base); ok || err != nil {
			t.Errorf("layers %v: current %v (%v)", layers, ok, err)
		}
	}
	builds := fd.builds()
	if err := mgr.EnsurePodResources(ctx, pod); err != nil || fd.builds() != builds+1 {
		t.Fatalf("not rebuilt: %v, builds %d -> %d", err, builds, fd.builds())
	}
	if c := fd.getContainer(PodContainerName(pod)); c == nil || c.imageID != fd.imageID(tag) {
		t.Fatalf("container %+v is not on the rebuilt image", c)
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
		{[]string{"a", "b"}, []string{"a", "b"}, true}, // the packages were there already
		{[]string{"a", "b"}, []string{"a", "x"}, false},
		{[]string{"a", "b"}, []string{"b", "a"}, false},
		{[]string{"a", "b"}, []string{"a"}, false},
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
		"ratchet-pod-img-a-0123:latest":              true,
		"localhost/ratchet-pod-img-a-0123:latest":    true,
		"docker.io/library/ratchet-pod-img-a:latest": true, // Podman's Docker API
		"ratchet-pod-img-a-0123":                     true,
		"localhost:5000/ratchet-pod-img-a:1":         true,
		"ratchet-sandbox:latest":                     false,
		"ratchet-pod-img-evil/base:1":                false,
		"evil/ratchet-pod-img:1":                     false,
		"localhost:5000/other:ratchet-pod-img-":      false,
	} {
		if got := isDerivedPodImageTag(tag); got != want {
			t.Errorf("isDerivedPodImageTag(%q) = %v, want %v", tag, got, want)
		}
	}
}

// The one-shot purge removes this instance's derived per-Pod images (also one
// no Pod in the store names) and stops the containers running one; other images and
// containers are left alone, and the next boot rebuilds from the base.
func TestPurgeDerivedPodImages(t *testing.T) {
	mgr, fd := newTestManager(t, "ratchet-sandbox:latest", func(c *config.Config) { c.InstanceID = "inst-a" })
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
	orphan := "docker.io/library/ratchet-pod-img-gone-0000:latest" // as Podman lists it
	fd.mu.Lock()
	fd.images[orphan] = true
	fd.setFakeImageLocked(orphan, orphan, map[string]string{InstanceLabel: "inst-a"})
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

// On an engine shared by two instances the purge removes only the images
// labelled for its own: the other instance's, unlabelled ones (whether or not
// a Pod here has that name) and their containers stay.
func TestPurgeDerivedPodImagesOnlyOwnInstance(t *testing.T) {
	a, fd := newTestManager(t, "ratchet-sandbox:latest", func(c *config.Config) { c.InstanceID = "inst-a" })
	cfgB := a.cfg
	cfgB.InstanceID = "inst-b"
	b, err := NewManager(cfgB)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	podA, podB, legacy := testPod("owna"), testPod("ownb"), testPod("legacy")
	for _, p := range []*model.Pod{&podA, &podB, &legacy} {
		p.ExtraPackages = []string{"jq"}
	}
	if err := a.EnsurePodResources(ctx, podA); err != nil {
		t.Fatal(err)
	}
	if err := b.EnsurePodResources(ctx, podB); err != nil {
		t.Fatal(err)
	}
	const unlabelled = "localhost/ratchet-pod-img-old-0000:latest"
	fd.mu.Lock()
	fd.images[unlabelled] = true
	fd.images[PodCustomImageName(legacy)] = true
	fd.removedImages = nil
	fd.mu.Unlock()
	idA, idB := fd.imageID(PodCustomImageName(podA)), fd.imageID(PodCustomImageName(podB))
	ctrB := fd.getContainer(PodContainerName(podB)).id

	// podB is in the list too, as with a copied database: its container is
	// the other instance's and must not be stopped, nor fail the purge.
	n, err := a.PurgeDerivedPodImages(ctx, []model.Pod{podA, podB, legacy})
	if err != nil || n != 1 {
		t.Fatalf("purge: n=%d err=%v, want 1 image", n, err)
	}
	fd.mu.Lock()
	removed := append([]string(nil), fd.removedImages...)
	keptB, keptOld, keptLegacy := fd.images[PodCustomImageName(podB)], fd.images[unlabelled], fd.images[PodCustomImageName(legacy)]
	fd.mu.Unlock()
	if len(removed) != 1 || removed[0] != idA {
		t.Fatalf("image removals asked of the engine = %v, want only %s", removed, idA)
	}
	if !keptB || !keptOld || !keptLegacy || fd.imageID(PodCustomImageName(podB)) != idB {
		t.Fatalf("kept: other instance's %v, unlabelled %v, unlabelled of a Pod here %v", keptB, keptOld, keptLegacy)
	}
	if c := fd.getContainer(PodContainerName(podA)); c != nil {
		t.Fatal("own container on a purged image survived")
	}
	if c := fd.getContainer(PodContainerName(podB)); c == nil || c.id != ctrB {
		t.Fatal("the other instance's container was touched")
	}
}

// Without an instance id nothing is provably ours: the purge fails (so it is
// not recorded as done) and removes nothing.
func TestPurgeDerivedPodImagesNeedsInstanceID(t *testing.T) {
	mgr, fd := newTestManager(t, "ratchet-sandbox:latest", nil)
	tag := "ratchet-pod-img-x-0000:latest"
	fd.mu.Lock()
	fd.images[tag] = true
	fd.mu.Unlock()
	if n, err := mgr.PurgeDerivedPodImages(context.Background(), nil); err == nil || n != 0 {
		t.Fatalf("purge without an instance id: n=%d err=%v", n, err)
	}
	fd.mu.Lock()
	defer fd.mu.Unlock()
	if !fd.images[tag] || len(fd.removedImages) != 0 {
		t.Fatalf("removed %v", fd.removedImages)
	}
}

// An unlabelled image the purge left is not trusted once the purge is
// recorded, even one whose base labels and layers check out: the Pod's next
// boot rebuilds it, labelled, and that build is reused after a restart.
func TestEnsureRebuildsUnlabelledDerivedImageAfterPurge(t *testing.T) {
	mgr, fd := newTestManager(t, "ratchet-sandbox:latest", func(c *config.Config) { c.InstanceID = "inst-a" })
	ctx := context.Background()
	pod := testPod("adopt")
	pod.ExtraPackages = []string{"jq"}
	tag := PodCustomImageName(pod)
	if err := mgr.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	fd.mu.Lock()
	delete(fd.imageLabels[tag], InstanceLabel)
	fd.mu.Unlock()
	builds := fd.builds()
	for i := 0; i < 2; i++ {
		m := restartedManager(t, mgr)
		m.SetDerivedPodImagesPurged()
		if err := m.EnsurePodResources(ctx, pod); err != nil {
			t.Fatal(err)
		}
		if fd.builds() != builds+1 {
			t.Fatalf("restart %d: builds %d -> %d, want one rebuild", i, builds, fd.builds())
		}
	}
	fd.mu.Lock()
	defer fd.mu.Unlock()
	if got := fd.imageLabels[tag][InstanceLabel]; got != "inst-a" {
		t.Fatalf("rebuilt image instance label = %q", got)
	}
}

// By name too, another instance's derived image is neither reused, replaced
// nor removed.
func TestForeignDerivedImageLeftAlone(t *testing.T) {
	mgr, fd := newTestManager(t, "ratchet-sandbox:latest", func(c *config.Config) { c.InstanceID = "inst-a" })
	ctx := context.Background()
	pod := testPod("foreign")
	pod.ExtraPackages = []string{"jq"}
	tag := PodCustomImageName(pod)
	fd.mu.Lock()
	fd.images[tag] = true
	fd.setFakeImageLocked(tag, "theirs", map[string]string{InstanceLabel: "inst-b"})
	fd.mu.Unlock()
	if err := mgr.EnsurePodResources(ctx, pod); !errors.Is(err, ErrForeignInstance) {
		t.Fatalf("ensure: %v, want ErrForeignInstance", err)
	}
	if _, err := mgr.BuildPodImage(ctx, pod, []string{"jq"}, nil); !errors.Is(err, ErrForeignInstance) {
		t.Fatalf("BuildPodImage: %v, want ErrForeignInstance", err)
	}
	// Clearing the list needs no image: it succeeds.
	if tag, err := mgr.BuildPodImage(ctx, pod, nil, nil); err != nil || tag != "" {
		t.Fatalf("BuildPodImage(empty) = %q, %v, want success", tag, err)
	}
	if err := mgr.RemovePodResources(ctx, pod, true); err != nil {
		t.Fatalf("RemovePodResources: %v", err)
	}
	fd.mu.Lock()
	defer fd.mu.Unlock()
	if !fd.images[tag] || fd.buildCount != 0 || len(fd.removedImages) != 0 {
		t.Fatalf("touched: present=%v builds=%d removed=%v", fd.images[tag], fd.buildCount, fd.removedImages)
	}
}

// An unlabelled image from before the upgrade is rebuilt first and removed
// only after that: a failed build (the apt mirrors are down) keeps the old
// image and the running container, boots nothing from it, and says the build
// is retried; the next use that builds replaces both.
func TestEnsureKeepsOldDerivedImageUntilRebuilt(t *testing.T) {
	for _, running := range []bool{true, false} {
		mgr, fd := newTestManager(t, "ratchet-sandbox:latest", func(c *config.Config) { c.InstanceID = "inst-a" })
		ctx := context.Background()
		pod := testPod("upgrade")
		pod.ExtraPackages = []string{"jq"}
		tag, cname := PodCustomImageName(pod), PodContainerName(pod)
		if err := mgr.EnsurePodResources(ctx, pod); err != nil {
			t.Fatal(err)
		}
		if !running {
			if err := mgr.ResetPodVM(ctx, pod); err != nil {
				t.Fatal(err)
			}
		}
		oldID, oldCtr := fd.imageID(tag), fd.getContainer(cname)
		fd.mu.Lock()
		delete(fd.imageLabels[tag], InstanceLabel)
		fd.removedImages = nil
		fd.buildStreamErr = "apt-get update: mirrors unreachable"
		fd.mu.Unlock()

		m := restartedManager(t, mgr)
		m.SetDerivedPodImagesPurged()
		for i := 0; i < 2; i++ {
			err := m.EnsurePodResources(ctx, pod)
			if err == nil || !strings.Contains(err.Error(), "failed") || !strings.Contains(err.Error(), "retried at its next use") || !strings.Contains(err.Error(), "mirrors unreachable") {
				t.Fatalf("running=%v: ensure with a failing build: %v", running, err)
			}
			fd.mu.Lock()
			kept, removed := fd.images[tag], len(fd.removedImages)
			fd.mu.Unlock()
			if !kept || removed != 0 || fd.imageID(tag) != oldID {
				t.Fatalf("running=%v: old image kept=%v, removals=%d", running, kept, removed)
			}
			if c := fd.getContainer(cname); c != oldCtr {
				t.Fatalf("running=%v: container changed by a failed build: %+v", running, c)
			}
		}

		fd.mu.Lock()
		fd.buildStreamErr = ""
		fd.mu.Unlock()
		if err := m.EnsurePodResources(ctx, pod); err != nil {
			t.Fatal(err)
		}
		c := fd.getContainer(cname)
		if c == nil || c == oldCtr || c.imageID == oldID || c.imageID != fd.imageID(tag) {
			t.Fatalf("running=%v: container not replaced: %+v", running, c)
		}
		fd.mu.Lock()
		removed, left := append([]string(nil), fd.removedImages...), len(fd.untagged)
		fd.mu.Unlock()
		if len(removed) != 1 || removed[0] != oldID || left != 0 {
			t.Fatalf("running=%v: removed %v (left %d), want only the old image %s", running, removed, left, oldID)
		}
	}
}

// An old image that also has another tag (another instance built the same
// one before images were labelled) stays when this Pod's is replaced.
func TestEnsureKeepsReplacedImageWithAnotherTag(t *testing.T) {
	mgr, fd := newTestManager(t, "ratchet-sandbox:latest", func(c *config.Config) { c.InstanceID = "inst-a" })
	pod := testPod("shared")
	pod.ExtraPackages = []string{"jq"}
	tag, other := PodCustomImageName(pod), "ratchet-pod-img-theirs-0000:latest"
	fd.mu.Lock()
	for _, n := range []string{tag, other} {
		fd.images[n] = true
		fd.setFakeImageLocked(n, "same-build", nil)
	}
	fd.mu.Unlock()
	if err := mgr.EnsurePodResources(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	fd.mu.Lock()
	defer fd.mu.Unlock()
	if !fd.images[other] || len(fd.removedImages) != 0 {
		t.Fatalf("the shared image was removed: %v", fd.removedImages)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A container kept after a failed rebuild stays tracked, so the idle reaper
// and the quotas see it: also when the caller gave up during the build, when
// a restarted server knew it only by name, and when it cannot be inspected.
// One that has stopped is cleared away even if the caller gave up.
func TestFailedDerivedBuildKeepsTrackingContainer(t *testing.T) {
	for _, tc := range []struct {
		name                                 string
		restart, cancel, inspectErr, stopped bool
	}{
		{name: "caller cancels during the build", cancel: true},
		{name: "restarted server", restart: true},
		{name: "restarted server, caller cancels", restart: true, cancel: true},
		{name: "inspect fails", inspectErr: true},
		{name: "container stopped, caller cancels", stopped: true, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, fd := newTestManager(t, "ratchet-sandbox:latest", func(c *config.Config) { c.InstanceID = "inst-a" })
			pod := testPod("kept")
			pod.ExtraPackages = []string{"jq"}
			cname := PodContainerName(pod)
			if err := m.EnsurePodResources(context.Background(), pod); err != nil {
				t.Fatal(err)
			}
			old := fd.getContainer(cname)
			fd.mu.Lock()
			delete(fd.imageLabels[PodCustomImageName(pod)], InstanceLabel)
			fd.buildStreamErr = "mirrors unreachable"
			old.running = !tc.stopped
			fd.mu.Unlock()
			if tc.restart {
				m = restartedManager(t, m)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			base, building := m.docker.httpc.Transport, false
			m.docker.httpc.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/build") {
					building = true
					if tc.cancel {
						cancel()
					}
				}
				if tc.inspectErr && building && strings.HasPrefix(r.URL.Path, "/containers/") {
					return nil, errors.New("engine hiccup")
				}
				return base.RoundTrip(r)
			})
			if err := m.EnsurePodResources(ctx, pod); err == nil {
				t.Fatal("ensure succeeded with a failing build")
			}

			tracked := m.getPodState(podKey(pod)).containerID
			m.runningMu.Lock()
			_, recorded := m.runningPods[podKey(pod)]
			m.runningMu.Unlock()
			if tc.stopped {
				if fd.getContainer(cname) != nil || tracked != "" || recorded {
					t.Fatalf("stopped container left: present=%v tracked=%q recorded=%v", fd.getContainer(cname) != nil, tracked, recorded)
				}
				return
			}
			if fd.getContainer(cname) != old || tracked != old.id || !recorded {
				t.Fatalf("kept=%v tracked=%q (want %q) recorded=%v", fd.getContainer(cname) == old, tracked, old.id, recorded)
			}
		})
	}
}
