package sandbox

import (
	"context"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestSameImageRef(t *testing.T) {
	// {got (inspected), want (asked for)}
	same := [][2]string{
		{"ratchet-sandbox:latest", "ratchet-sandbox:latest"},
		{"ratchet-sandbox:latest", "ratchet-sandbox"},
		{"localhost/ratchet-sandbox:latest", "ratchet-sandbox:latest"},
		{"localhost/ratchet-sandbox:latest", "ratchet-sandbox"},
		{"localhost/ratchet-pod-img-x-0a1b2c3d:latest", " ratchet-pod-img-x-0a1b2c3d:latest "},
		{"docker.io/library/debian:trixie", "debian:trixie"},
		{"docker.io/library/debian:trixie", "library/debian:trixie"},
		{"docker.io/foo/bar:1", "foo/bar:1"},
		{"localhost/foo/bar:1", "foo/bar:1"},
		{"ghcr.io/a/b:2", "ghcr.io/a/b:2"},
		{"localhost:5000/img:latest", "localhost:5000/img"},
		{"localhost/foo:latest", "localhost/foo"},
	}
	for _, c := range same {
		if !sameImageRef(c[0], c[1]) {
			t.Errorf("sameImageRef(got %q, want %q) = false, want true", c[0], c[1])
		}
	}
	// Different images, in either direction.
	differ := [][2]string{
		{"localhost/foo:latest", "docker.io/library/foo:latest"},
		{"docker.io/user/x:latest", "localhost/user/x:latest"},
		{"localhost/library/foo:latest", "foo:latest"},
		{"docker.io/foo:latest", "foo:latest"},
		{"ratchet-sandbox:latest", "ratchet-sandbox:v2"},
		{"localhost/ratchet-sandbox:latest", "ratchet-sandbox:v2"},
		{"ratchet-sandbox:latest", "ratchet-pod-img-x-0a1b2c3d:latest"},
		{"ghcr.io/a/b:2", "a/b:2"},
		{"localhost:5000/img:latest", "img:latest"},
		{"ratchet-sandbox:latest", ""},
	}
	for _, c := range differ {
		if sameImageRef(c[0], c[1]) || sameImageRef(c[1], c[0]) {
			t.Errorf("sameImageRef(%q, %q) matched in some direction, want no match", c[0], c[1])
		}
	}
}

func TestOnNetwork(t *testing.T) {
	insp := func(mode string, nets ...string) *ContainerInspect {
		var ci ContainerInspect
		ci.HostConfig.NetworkMode = mode
		ci.NetworkSettings.Networks = map[string]struct {
			NetworkID   string `json:"NetworkID"`
			Gateway     string `json:"Gateway"`
			IPv6Gateway string `json:"IPv6Gateway"`
		}{}
		for _, n := range nets {
			ci.NetworkSettings.Networks[n] = struct {
				NetworkID   string `json:"NetworkID"`
				Gateway     string `json:"Gateway"`
				IPv6Gateway string `json:"IPv6Gateway"`
			}{}
		}
		return &ci
	}
	if !onNetwork(insp("ratchet-net-a", "ratchet-net-a"), "ratchet-net-a") {
		t.Error("Docker-style inspect not matched")
	}
	if !onNetwork(insp("bridge", "ratchet-net-a"), "ratchet-net-a") {
		t.Error("Podman-style inspect not matched")
	}
	if onNetwork(insp("bridge", "podman"), "ratchet-net-a") {
		t.Error("container on another network matched")
	}
	if onNetwork(insp("container:abc"), "ratchet-net-a") || onNetwork(insp("host", "ratchet-net-a"), "ratchet-net-a") || onNetwork(nil, "ratchet-net-a") {
		t.Error("non-bridge network mode matched")
	}
}

// TestEnsureReusesRunningPodWithPodmanInspect: an unchanged running Pod (and
// its firewall sidecar) is reused on re-ensure, in memory and after a restart,
// when inspect answers the way Podman's compatible API does (issue #81).
func TestEnsureReusesRunningPodWithPodmanInspect(t *testing.T) {
	for _, mode := range []string{model.EgressModeStandard, model.EgressModeOffline} {
		t.Run(mode, func(t *testing.T) {
			m, f := newTestManager(t, "", nil)
			f.mu.Lock()
			f.podmanInspect = true
			f.mu.Unlock()
			pod := testPod("reuse")
			pod.EgressPolicy = &model.PodEgressPolicy{Mode: mode}
			ctx := context.Background()
			ids := func() (string, string) {
				f.mu.Lock()
				defer f.mu.Unlock()
				var pid, fid string
				if c := f.containers[PodContainerName(pod)]; c != nil {
					pid = c.id
				}
				if c := f.containers[PodFirewallContainerName(pod)]; c != nil {
					fid = c.id
				}
				return pid, fid
			}
			if err := m.EnsurePodResources(ctx, pod); err != nil {
				t.Fatalf("first ensure: %v", err)
			}
			pid, fid := ids()
			if pid == "" || (mode != model.EgressModeOffline && fid == "") {
				t.Fatalf("containers not created: pod=%q fw=%q", pid, fid)
			}
			if err := m.EnsurePodResources(ctx, pod); err != nil {
				t.Fatalf("second ensure: %v", err)
			}
			m.mu.Lock()
			m.pods = map[string]*podState{} // a server restart forgets in-memory IDs
			m.mu.Unlock()
			if err := m.EnsurePodResources(ctx, pod); err != nil {
				t.Fatalf("ensure after restart: %v", err)
			}
			if p2, f2 := ids(); p2 != pid || f2 != fid {
				t.Fatalf("running Pod recreated: pod %s -> %s, fw %s -> %s", pid, p2, fid, f2)
			}

			// A real spec change (another sandbox image) still recreates.
			m.cfg.SandboxImage = "ratchet-sandbox:v2"
			f.mu.Lock()
			f.images["ratchet-sandbox:v2"] = true
			f.mu.Unlock()
			if err := m.EnsurePodResources(ctx, pod); err != nil {
				t.Fatalf("ensure with new image: %v", err)
			}
			if p3, _ := ids(); p3 == pid {
				t.Fatal("Pod not recreated after its image changed")
			}
		})
	}
}
