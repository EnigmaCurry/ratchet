package sandbox

import (
	"context"
	"testing"
)

// TestDockerClientPidMode: HostConfig.PidMode reaches the engine on create
// (only when set) and comes back from inspect, which the encrypted-Pod
// helper's reuse check reads.
func TestDockerClientPidMode(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	ctx := context.Background()
	id, err := m.docker.CreateContainer(ctx, "joined", ContainerCreateConfig{
		Image:      "ratchet-sandbox:latest",
		HostConfig: HostConfig{PidMode: "container:cid-target"},
	})
	if err != nil {
		t.Fatal(err)
	}
	insp, err := m.docker.InspectContainer(ctx, id)
	if err != nil || insp.HostConfig.PidMode != "container:cid-target" {
		t.Fatalf("inspect PidMode = %q, %v", insp.HostConfig.PidMode, err)
	}
	if _, err := m.docker.CreateContainer(ctx, "plain", ContainerCreateConfig{Image: "ratchet-sandbox:latest"}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if pm := f.containers["plain"].pidMode; pm != "" {
		t.Fatalf("unset PidMode sent as %q", pm)
	}
}
