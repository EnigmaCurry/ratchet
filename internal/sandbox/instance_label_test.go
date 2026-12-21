package sandbox

import (
	"bytes"
	"context"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestInstanceLabelOnEveryCreatedResource (#129): with an instance id, every
// container (Pod, firewall sidecar, crypt helper, volume-usage helper),
// volume and network the manager creates carries ratchet.instance=<id>,
// beside the labels it set itself; without one, nothing gets the label.
func TestInstanceLabelOnEveryCreatedResource(t *testing.T) {
	m, f := newTestManager(t, "", func(c *config.Config) { c.InstanceID = "inst-a" })
	ctx := context.Background()
	f.mu.Lock()
	f.infoKind = "docker"
	f.duHandler = func(c *fakeContainer, cmd []string) (string, string, int) { return "4\t/ratchet-volume\n", "", 0 }
	f.mu.Unlock()

	std := testPod("stdpod")
	std.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeStandard}
	if err := m.EnsurePodResources(ctx, std); err != nil {
		t.Fatalf("ensure standard pod: %v", err)
	}
	enc := testPod("encpod")
	enc.Encrypted = true
	enc.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeOffline}
	m.SetKeyring(&fakeKeyring{deks: map[string][]byte{enc.ID: bytes.Repeat([]byte{0xab}, 32)}})
	if err := m.EnsurePodResources(ctx, enc); err != nil {
		t.Fatalf("ensure encrypted pod: %v", err)
	}
	if _, err := m.PodVolumeUsage(ctx, std, "alice", true); err != nil {
		t.Fatalf("volume usage: %v", err)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	for _, key := range []string{
		"container:" + PodContainerName(std),
		"container:" + PodFirewallContainerName(std),
		"container:" + PodVolumeUsageHelperName(std),
		"volume:" + PodVolumeName(std),
		"network:" + PodNetworkName(std),
		"container:" + PodContainerName(enc),
		"container:" + PodCryptHelperName(enc),
		"volume:" + PodVolumeName(enc),
	} {
		if _, ok := f.createdLabels[key]; !ok {
			t.Errorf("%s was never created", key)
		}
	}
	for key, labels := range f.createdLabels {
		if labels[InstanceLabel] != "inst-a" {
			t.Errorf("%s labels %v lack %s=inst-a", key, labels, InstanceLabel)
		}
	}
	if l := f.createdLabels["network:"+PodNetworkName(std)]; l["ratchet.pod"] != podResourceKey(std) {
		t.Errorf("network lost its ratchet.pod label: %v", l)
	}
	if l := f.createdLabels["volume:"+PodVolumeName(std)]; l["ratchet.pod"] != podResourceKey(std) {
		t.Errorf("volume lacks ratchet.pod: %v", l)
	}
	if l := f.createdLabels["container:"+PodContainerName(std)]; l[podHardeningLabel] == "" {
		t.Errorf("pod container lost its hardening label: %v", l)
	}
	if l := f.createdLabels["container:"+PodCryptHelperName(enc)]; l["ratchet.role"] != cryptHelperRole {
		t.Errorf("crypt helper lost its role label: %v", l)
	}
}

func TestNoInstanceLabelWithoutInstanceID(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("plain")
	pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeStandard}
	if err := m.EnsurePodResources(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.createdLabels) == 0 {
		t.Fatal("nothing created")
	}
	for key, labels := range f.createdLabels {
		if _, ok := labels[InstanceLabel]; ok {
			t.Errorf("%s has %s without an instance id: %v", key, InstanceLabel, labels)
		}
	}
}

// TestPodResourceKeyMatchesCleanScript pins podResourceKey to the rule
// deploy/podman/clean.sh recomputes in shell for resources made before the
// instance label (its test, deploy/podman/clean_test.go, uses this value).
func TestPodResourceKeyMatchesCleanScript(t *testing.T) {
	if got := podResourceKey(model.Pod{ID: "pod-legacy", OwnerUserID: "u1", Slug: "legacy"}); got != "legacy-2b0232aa" {
		t.Fatalf("podResourceKey = %q; update deploy/podman/clean.sh's rule too", got)
	}
	if got := podResourceKey(model.Pod{ID: "pod-plain", Slug: "plain"}); got != "plain" {
		t.Fatalf("podResourceKey without owner = %q", got)
	}
}
