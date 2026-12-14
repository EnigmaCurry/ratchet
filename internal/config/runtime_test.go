package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveContainerHostAndRuntimeValidation(t *testing.T) {
	// Explicit RATCHET_CONTAINER_HOST works as alias for RATCHET_DOCKER_HOST.
	t.Setenv("RATCHET_DOCKER_HOST", "")
	t.Setenv("RATCHET_CONTAINER_HOST", "unix:///tmp/custom-podman.sock")
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("CONTAINER_HOST", "")
	if got := resolveContainerHost("auto"); got != "unix:///tmp/custom-podman.sock" {
		t.Fatalf("resolveContainerHost = %q, want unix:///tmp/custom-podman.sock", got)
	}

	// Explicit runtime=podman discovers XDG_RUNTIME_DIR/podman/podman.sock.
	xdg := t.TempDir()
	sockDir := filepath.Join(xdg, "podman")
	if err := os.MkdirAll(sockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(sockDir, "podman.sock")
	if err := os.WriteFile(sockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RATCHET_CONTAINER_HOST", "")
	t.Setenv("XDG_RUNTIME_DIR", xdg)
	if got := resolveContainerHost("podman"); got != "unix://"+sockPath {
		t.Fatalf("resolveContainerHost(podman) = %q, want unix://%s", got, sockPath)
	}

	// Unknown RATCHET_CONTAINER_RUNTIME rejected by Validate().
	if err := (Config{ContainerRuntime: "lxc", ListenAddr: "127.0.0.1:8080"}).Validate(); err == nil {
		t.Fatalf("expected error for unknown ContainerRuntime")
	}
	for _, okMode := range []string{"", "auto", "docker", "podman"} {
		if err := (Config{ContainerRuntime: okMode, ListenAddr: "127.0.0.1:8080"}).Validate(); err != nil {
			t.Fatalf("Validate(ContainerRuntime=%q) unexpected err: %v", okMode, err)
		}
	}
}
