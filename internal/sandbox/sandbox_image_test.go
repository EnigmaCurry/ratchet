package sandbox

import (
	"context"
	"errors"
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
