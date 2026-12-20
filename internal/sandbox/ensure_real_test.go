package sandbox

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestEnsureReusesRunningPodOnPodmanReal boots an (offline) Pod through
// podman's Docker-compatible API with the sandbox image named by a short
// reference, then ensures it again with fresh in-memory state, as a server
// restart or a services reload does. Podman reports Config.Image as the
// resolved "localhost/..." reference, which once failed the reuse check and
// recreated the running container (restarting all Pod services) every time.
func TestEnsureReusesRunningPodOnPodmanReal(t *testing.T) {
	tb := newTmuxBox(t) // skips under -short or without a runtime; prepares tmuxTestImage
	if tb.rt != "podman" {
		t.Skip("needs podman system service")
	}
	t.Run("offline", func(t *testing.T) {
		ensureReuseOnPodman(t, model.EgressModeOffline, tmuxTestImage)
	})
	t.Run("standard with firewall sidecar", func(t *testing.T) {
		ensureReuseOnPodman(t, model.EgressModeStandard, fwTestImage(t))
	})
}

// fwTestImage is debian:trixie-slim with nftables, enough for the ratchet-fw
// sidecar to load its rules; built once and kept like tmuxTestImage.
func fwTestImage(t *testing.T) string {
	t.Helper()
	const img = "localhost/ratchet-fwtest:trixie"
	if exec.Command("podman", "image", "inspect", img).Run() == nil {
		return img
	}
	name := "ratchet-fwtest-build-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	out, err := exec.Command("podman", "run", "--name", name, "docker.io/library/debian:trixie-slim",
		"sh", "-c", "apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends nftables >/dev/null").CombinedOutput()
	if err != nil {
		_ = exec.Command("podman", "rm", "-f", name).Run()
		t.Skipf("cannot prepare debian:trixie-slim with nftables (%v): %s", err, lastLines(out, 5))
	}
	out, err = exec.Command("podman", "commit", name, img).CombinedOutput()
	_ = exec.Command("podman", "rm", "-f", name).Run()
	if err != nil {
		t.Skipf("cannot commit firewall test image (%v): %s", err, lastLines(out, 5))
	}
	return img
}

func ensureReuseOnPodman(t *testing.T, mode, image string) {
	tmp := t.TempDir()
	conf := filepath.Join(tmp, "containers.conf")
	if err := os.WriteFile(conf, []byte("[engine]\nexit_command_delay = 5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(tmp, "podman.sock")
	svc := exec.Command("podman", "system", "service", "--time=0", "unix://"+sock)
	svc.Env = append(os.Environ(), "CONTAINERS_CONF_OVERRIDE="+conf)
	if err := svc.Start(); err != nil {
		t.Skipf("podman system service: %v", err)
	}
	for i := 0; i < 100; i++ {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	slug := "bl81-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	pod := model.Pod{ID: "pod-" + slug, Slug: slug, EgressPolicy: &model.PodEgressPolicy{Mode: mode}}
	var m *SandboxManager
	t.Cleanup(func() {
		_ = exec.Command("podman", "rm", "-f", "-t", "0", PodContainerName(pod)).Run()
		_ = exec.Command("podman", "rm", "-f", "-t", "0", PodFirewallContainerName(pod)).Run()
		_ = exec.Command("podman", "network", "rm", "-f", PodNetworkName(pod)).Run()
		_ = exec.Command("podman", "volume", "rm", "-f", PodVolumeName(pod)).Run()
		if m != nil {
			m.docker.transport.CloseIdleConnections()
		}
		stopCmdGracefully(svc, 5*time.Second)
	})

	cfg := config.Config{
		DockerHost:   "unix://" + sock,
		SandboxImage: strings.TrimPrefix(image, "localhost/"),
	}
	newMgr := func() *SandboxManager {
		mgr, err := NewManager(cfg)
		if err != nil {
			t.Fatal(err)
		}
		m = mgr
		return mgr
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	ensure := func(mgr *SandboxManager) string {
		ps := mgr.getPodState(podKey(pod))
		ps.mu.Lock()
		defer ps.mu.Unlock()
		ps.pod = pod
		cid, err := mgr.ensureLocked(ctx, ps, pod)
		if cid == "" {
			t.Fatalf("ensure: %v", err)
		}
		return cid
	}

	fwID := func() string {
		if mode == model.EgressModeOffline {
			return ""
		}
		out, err := exec.Command("podman", "inspect", "--format", "{{.Id}}", PodFirewallContainerName(pod)).Output()
		if err != nil {
			t.Fatalf("inspect firewall sidecar: %v", err)
		}
		return strings.TrimSpace(string(out))
	}
	first := ensure(newMgr())
	firstFW := fwID()
	img, err := exec.Command("podman", "inspect", "--format", "{{.ImageName}}", first).Output()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("asked for %q, podman reports %q", cfg.SandboxImage, strings.TrimSpace(string(img)))

	// Same manager (in-memory containerID known), then a fresh one (restart).
	if again := ensure(m); again != first {
		t.Fatalf("running Pod container recreated on re-ensure: %s -> %s", first, again)
	}
	start := time.Now()
	if again := ensure(newMgr()); again != first {
		t.Fatalf("running Pod container recreated after restart: %s -> %s", first, again)
	}
	t.Logf("re-ensure of the running Pod took %s", time.Since(start))
	if fw := fwID(); fw != firstFW {
		t.Fatalf("firewall sidecar recreated: %s -> %s", firstFW, fw)
	}
}
