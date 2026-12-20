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

// TestBootstrapIgnoresPlantedToolsOnPodmanReal (backlog #121): a bot plants
// bash, sh, mkdir, chmod, ssh-agent, ssh-add, flock, timeout and mise in
// ~/.local/bin (each logs its call and sleeps for ten minutes), on the
// persistent volume, and the Pod VM is reset. The next boot's bootstrap,
// under ps.mu, never calls a planted program and returns promptly, while
// the bot's own /workspace/etc/bootstrap.sh still runs, with the Pod's env
// and PATH. A bootstrap.sh that never ends is killed after
// bootstrapScriptTimeout and frees ps.mu. Skipped under -short or without
// Podman.
func TestBootstrapIgnoresPlantedToolsOnPodmanReal(t *testing.T) {
	if testing.Short() {
		t.Skip("real Podman test skipped with -short")
	}
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skip("needs podman")
	}
	img := cleanExecTestImage(t)
	sock := startTestPodmanService(t)

	slug := "bl121-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	pod := model.Pod{ID: "pod-" + slug, Slug: slug, EgressPolicy: &model.PodEgressPolicy{Mode: model.EgressModeOffline}}
	var m *SandboxManager
	t.Cleanup(func() {
		removeRealPod(pod)
		if m != nil {
			m.docker.transport.CloseIdleConnections()
		}
	})
	mgr, err := NewManager(config.Config{DockerHost: "unix://" + sock, SandboxImage: strings.TrimPrefix(img, "localhost/")})
	if err != nil {
		t.Fatal(err)
	}
	m = mgr
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("first boot: %v", err)
	}

	podExec := func(script string) string {
		t.Helper()
		out, err := exec.Command("podman", "--url", "unix://"+sock, "exec", "--user", sandboxUserSpec,
			"--env", rootExecPath, PodContainerName(pod), "/bin/sh", "-c", script).CombinedOutput()
		if err != nil {
			t.Fatalf("podman exec %q: %v: %s", script, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	// The bot's bootstrap.sh records its PATH and a variable of the Pod's
	// env; the planted tools go on the volume, in ~/.local/bin.
	var plant strings.Builder
	plant.WriteString("set -e\n")
	plant.WriteString("printf '#!/bin/sh\\necho \"PATH=$PATH\" > /workspace/boot-env\\necho \"MISE_YES=$MISE_YES\" >> /workspace/boot-env\\n' > /workspace/etc/bootstrap.sh\n")
	plant.WriteString("/bin/chmod 0755 /workspace/etc/bootstrap.sh\n")
	plant.WriteString("printf '[tools]\\n' > /workspace/home/.config/mise/config.toml\n")
	plant.WriteString("cd /workspace/home/.local/bin\n")
	for _, n := range []string{"bash", "sh", "mkdir", "chmod", "ssh-agent", "ssh-add", "flock", "timeout", "mise", "tr", "kill", "rm", "printf"} {
		plant.WriteString("printf '#!/bin/sh\\necho \"$0 $*\" >> /workspace/planted-hits\\nexec /bin/sleep 600\\n' > " + n + "\n")
		plant.WriteString("/bin/chmod 0755 " + n + "\n")
	}
	podExec(plant.String())

	ps := m.getPodState(podKey(pod))
	boot := func(name string, bound time.Duration) error {
		t.Helper()
		if err := m.ResetPodVM(ctx, pod); err != nil {
			t.Fatalf("%s: ResetPodVM: %v", name, err)
		}
		bctx, bcancel := context.WithTimeout(ctx, 2*time.Minute)
		defer bcancel()
		start := time.Now()
		err := m.EnsurePodResources(bctx, pod)
		took := time.Since(start)
		t.Logf("%s: EnsurePodResources: %v after %s", name, err, took.Round(time.Millisecond))
		if took > bound {
			t.Fatalf("%s: the boot took %s", name, took.Round(time.Millisecond))
		}
		if !ps.mu.TryLock() {
			t.Fatalf("%s: returned with ps.mu still held", name)
		}
		ps.mu.Unlock()
		return err
	}

	if err := boot("planted tools", 30*time.Second); err != nil {
		t.Fatalf("boot with planted tools: %v", err)
	}
	if hits := podExec(`/bin/cat /workspace/planted-hits 2>/dev/null || true`); hits != "" {
		t.Fatalf("bootstrap ran planted programs:\n%s", hits)
	}
	// The skeleton and the ssh-agent are there; bootstrap.sh ran with the
	// Pod's env (its PATH starts with the bot's dirs; MISE_YES is the
	// container's).
	if got := podExec(`[ -d /workspace/.ratchet/procs ] && { [ ! -x /usr/bin/ssh-agent ] || [ -S /tmp/ratchet-ssh-agent/agent.sock ]; } && echo ok`); got != "ok" {
		t.Fatalf("skeleton or ssh-agent missing: %q", got)
	}
	env := podExec(`/bin/cat /workspace/boot-env`)
	if !strings.Contains(env, "PATH=/workspace/home/.local/share/mise/shims:/workspace/home/.local/bin:") || !strings.Contains(env, "MISE_YES=1") {
		t.Fatalf("bootstrap.sh env:\n%s", env)
	}

	// A bootstrap.sh that never ends is killed after bootstrapScriptTimeout.
	old := bootstrapScriptTimeout
	bootstrapScriptTimeout = 3 * time.Second
	t.Cleanup(func() { bootstrapScriptTimeout = old })
	podExec(`printf '#!/bin/sh\nexec /bin/sleep 600\n' > /workspace/etc/bootstrap.sh`)
	err = boot("endless bootstrap.sh", bootstrapScriptTimeout+svcExecSlack+20*time.Second)
	if err == nil || !strings.Contains(err.Error(), "bootstrap failed (exit 137)") {
		t.Fatalf("endless bootstrap.sh: err = %v, want exit 137", err)
	}
	if got := podExec(`for p in /proc/[0-9]*; do c=$(/usr/bin/tr '\0' ' ' < $p/cmdline 2>/dev/null); case "$c" in "/bin/sleep 600 "*) echo "$c";; esac; done; true`); got != "" {
		t.Fatalf("bootstrap.sh still running: %s", got)
	}
}
