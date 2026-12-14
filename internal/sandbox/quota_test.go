package sandbox

import (
	"context"
	"errors"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestTenantIsolatedResourceNamesAndUserQuotas(t *testing.T) {
	pAlice := model.Pod{ID: "pod-alice-1", OwnerUserID: "u-alice", Slug: "webapp"}
	pBob := model.Pod{ID: "pod-bob-1", OwnerUserID: "u-bob", Slug: "webapp"}
	if PodContainerName(pAlice) == PodContainerName(pBob) {
		t.Fatalf("expected distinct container names for different tenants with same slug: %q", PodContainerName(pAlice))
	}
	if PodVolumeName(pAlice) == PodVolumeName(pBob) {
		t.Fatalf("expected distinct volume names for different tenants with same slug")
	}
	if PodNetworkName(pAlice) == PodNetworkName(pBob) {
		t.Fatalf("expected distinct network names for different tenants with same slug")
	}

	// Enforce per-user max_running_pods = 1 without blocking other tenants.
	mgr, _ := newTestManager(t, "", nil)
	mgr.SetUserQuotaLookup(func(_ context.Context, userID string) (UserQuota, error) {
		if userID == "u-alice" {
			return UserQuota{MaxRunningPods: 1, MaxTotalCPUs: 2.0, MaxTotalMemoryMB: 2048}, nil
		}
		return UserQuota{}, nil
	})
	ctx := context.Background()

	if err := mgr.EnsurePodResources(ctx, pAlice); err != nil {
		t.Fatalf("EnsurePodResources alice #1: %v", err)
	}
	// Second Pod for Alice exceeds MaxRunningPods=1.
	pAlice2 := model.Pod{ID: "pod-alice-2", OwnerUserID: "u-alice", Slug: "api"}
	if err := mgr.EnsurePodResources(ctx, pAlice2); !errors.Is(err, model.ErrUserQuotaExceeded) {
		t.Fatalf("expected ErrUserQuotaExceeded for alice #2, got %v", err)
	}
	// Bob is unaffected by Alice's quota!
	if err := mgr.EnsurePodResources(ctx, pBob); err != nil {
		t.Fatalf("EnsurePodResources bob should succeed: %v", err)
	}
	// Resetting Alice #1 frees her running slot so Alice #2 can boot.
	if err := mgr.ResetPodVM(ctx, pAlice); err != nil {
		t.Fatalf("ResetPodVM alice #1: %v", err)
	}
	if err := mgr.EnsurePodResources(ctx, pAlice2); err != nil {
		t.Fatalf("EnsurePodResources alice #2 after reset: %v", err)
	}
}
