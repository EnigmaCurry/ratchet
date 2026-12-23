package podman_test

import (
	"path/filepath"
	"strings"
	"testing"
)

// twoInstances is what an engine shared by instances mine and other holds:
// Pod resources and extra-packages images of each, an unlabelled image from
// before the label, and an image that only inherited mine's label.
func twoInstances(mine, other string) []res {
	return []res{
		{"container", "ratchet-pod-a-1", mine}, {"network", "ratchet-net-a-1", mine}, {"volume", "ratchet-ws-a-1", mine},
		{"image", "ratchet-pod-img-a-1:latest", mine}, {"image", "ratchet-pod-img-a-2:latest", mine},
		{"container", "ratchet-pod-b-1", other}, {"network", "ratchet-net-b-1", other}, {"volume", "ratchet-ws-b-1", other},
		{"image", "ratchet-pod-img-b-1:latest", other},
		{"image", "ratchet-pod-img-old:latest", ""},
		{"image", "someapp:latest", mine}, {"image", "ratchet:latest", ""},
	}
}

var (
	mineRemoved = []string{
		"container ratchet-pod-a-1", "network ratchet-net-a-1", "volume ratchet-ws-a-1",
		"image ratchet-pod-img-a-1:latest", "image ratchet-pod-img-a-2:latest",
	}
	othersKept = []string{
		"container ratchet-pod-b-1", "network ratchet-net-b-1", "volume ratchet-ws-b-1",
		"image ratchet-pod-img-b-1:latest", "image ratchet-pod-img-old:latest",
		"image someapp:latest", "image ratchet:latest",
	}
)

// destroyRun returns the run and env file that destroy the instance id on
// runtime; id "" is an instance whose data (and so its id) is gone.
func destroyRun(t *testing.T, runtime, id string, o cleanRun) (cleanRun, string) {
	t.Helper()
	if runtime == "podman" {
		data := filepath.Join(t.TempDir(), "gone")
		if id != "" {
			data = instance(t, id, nil)
		}
		return o, "RATCHET_RUNTIME=podman\nRATCHET_PODMAN_DATA_DIR=" + data + "\n"
	}
	if id != "" {
		o.stubData = instance(t, id, nil)
		o = withDataVolume(o, "ratchet")
	}
	return o, "RATCHET_PROJECT_NAME=ratchet\n"
}

// imageRef is how runtime's engine lists the image name.
func imageRef(runtime, name string) string {
	if runtime == "podman" {
		return "localhost/" + name
	}
	return name
}

// TestDeployDestroySharedEngine (#175): on an engine shared by two instances
// destroy removes this instance's labelled resources, images included, and
// leaves the other's and the unlabelled image, which it names in a hint.
func TestDeployDestroySharedEngine(t *testing.T) {
	for _, runtime := range []string{"compose", "podman"} {
		t.Run(runtime, func(t *testing.T) {
			o, envFile := destroyRun(t, runtime, "inst-a", cleanRun{
				resources: twoInstances("inst-a", "inst-b"),
				uses:      map[string][]string{"ratchet-pod-a-1": {"ratchet-pod-img-a-1:latest"}},
			})
			removed, kept, out, err := deployRun(t, o, envFile, "destroy")
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			want := othersKept
			if runtime == "compose" {
				want = append([]string{"volume ratchet_ratchet-data"}, want...) // compose down -v is stubbed
			}
			expectSet(t, "removed", removed, mineRemoved...)
			expectSet(t, "kept", kept, want...)
			if !strings.Contains(out, "keeping unlabelled images") || !strings.Contains(out, "image rm "+imageRef(runtime, "ratchet-pod-img-old:latest")+"\n") {
				t.Errorf("no hint for the unlabelled image:\n%s", out)
			}
			if !strings.Contains(out, "  image     "+imageRef(runtime, "ratchet-pod-img-a-1:latest")+"\n") {
				t.Errorf("image not listed before the confirmation:\n%s", out)
			}
			if strings.Contains(out, "ratchet-pod-img-b-1") {
				t.Errorf("another instance's image is named:\n%s", out)
			}
		})
	}
}

// TestDeployDestroyUnknownID (#175): without an instance id destroy removes
// no Pod resource or image, and says how to do it by hand; a
// RATCHET_INSTANCE_ID in the (shared) env file is mentioned, not selected by.
func TestDeployDestroyUnknownID(t *testing.T) {
	for _, runtime := range []string{"compose", "podman"} {
		for _, envID := range []string{"", "inst-a"} {
			t.Run(runtime+" env="+envID, func(t *testing.T) {
				res := twoInstances("inst-a", "inst-b")
				o, envFile := destroyRun(t, runtime, "", cleanRun{resources: res})
				if envID != "" {
					envFile += "RATCHET_INSTANCE_ID=" + envID + "\n"
				}
				removed, kept, out, err := deployRun(t, o, envFile, "destroy")
				if err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
				if len(removed) != 0 || len(kept) != len(res) {
					t.Errorf("removed %v, kept %v", removed, kept)
				}
				if !strings.Contains(out, "no instance id: skipping labelled Pod resources") || !strings.Contains(out, "--filter label=ratchet.instance=ID") {
					t.Errorf("no by-hand hint:\n%s", out)
				}
				if strings.Contains(out, "RATCHET_INSTANCE_ID, inst-a") != (envID != "") {
					t.Errorf("env id %q in the hint:\n%s", envID, out)
				}
			})
		}
	}
}

// TestDeployDestroyImageFailures: an image another container still uses is
// refused by the engine (removal is unforced) and named, and a failing image
// listing removes none; the rest of the destroy goes on.
func TestDeployDestroyImageFailures(t *testing.T) {
	for _, runtime := range []string{"compose", "podman"} {
		t.Run(runtime, func(t *testing.T) {
			o, envFile := destroyRun(t, runtime, "inst-a", cleanRun{
				resources: twoInstances("inst-a", "inst-b"),
				uses:      map[string][]string{"ratchet-pod-b-1": {"ratchet-pod-img-a-1:latest"}},
			})
			removed, _, out, err := deployRun(t, o, envFile, "destroy")
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if r := set(removed); r["image ratchet-pod-img-a-1:latest"] || !r["image ratchet-pod-img-a-2:latest"] {
				t.Errorf("removed %v", removed)
			}
			if !strings.Contains(out, "could not remove image "+imageRef(runtime, "ratchet-pod-img-a-1:latest")) {
				t.Errorf("in-use image not named:\n%s", out)
			}

			o, envFile = destroyRun(t, runtime, "inst-a", cleanRun{
				resources: twoInstances("inst-a", "inst-b"), env: []string{"STUB_IMAGE_LS_FAIL=1"}})
			removed, _, out, err = deployRun(t, o, envFile, "destroy")
			if err != nil || !strings.Contains(out, "cannot list images") {
				t.Fatalf("%v\n%s", err, out)
			}
			expectSet(t, "removed", removed, mineRemoved[:3]...)
		})
	}
}
