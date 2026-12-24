package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// newTestSandbox returns what newSandbox makes of a store with the user u, and of an engine
// that runs a container with 1 CPU and 512 MiB for each Pod it is asked for, or that running
// lists. updates gets the bodies of the changes of limits.
func newTestSandbox(t *testing.T, running ...model.Pod) (sb *sandbox.SandboxManager, st *store.SQLiteStore, vt *vault.Vault, updates chan string) {
	st, err := store.Open(filepath.Join(t.TempDir(), "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if _, err := st.EnsureUser(context.Background(), "u", "u", model.UserRoleUser); err != nil {
		t.Fatal(err)
	}
	list := []map[string]any{}
	for _, pod := range running {
		if _, err := st.CreatePod(context.Background(), pod); err != nil {
			t.Fatal(err)
		}
		list = append(list, map[string]any{"Id": "cid-" + pod.ID, "Names": []string{"/" + sandbox.PodContainerName(pod)}})
	}
	updates = make(chan string, 10)
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_ = json.NewEncoder(w).Encode(list)
		case strings.Contains(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "cid", "State": map[string]any{"Running": true},
				"HostConfig": map[string]any{"NanoCpus": int64(1e9), "Memory": int64(512 << 20)}})
		case strings.HasSuffix(r.URL.Path, "/update"):
			body, _ := io.ReadAll(r.Body)
			updates <- string(body)
			_, _ = io.WriteString(w, "{}")
		default:
			http.Error(w, `{"message":"test engine"}`, http.StatusInternalServerError)
		}
	}))
	t.Cleanup(engine.Close)
	vt = vault.New()
	if sb, err = newSandbox(config.Config{DataDir: t.TempDir(), DockerHost: "tcp://" + engine.Listener.Addr().String()}, st, vt); err != nil {
		t.Fatal(err)
	}
	return sb, st, vt, updates
}

// TestSandboxReadsStoredLimits: a container gets the limits that are in the store, not those
// of a caller that read the Pod before they were saved.
func TestSandboxReadsStoredLimits(t *testing.T) {
	old := model.Pod{ID: "p", Slug: "p", OwnerUserID: "u", CreatedBy: "u", CPULimit: 0.5, MemoryLimitMB: 256}
	sb, _, _, updates := newTestSandbox(t, old)
	old.CPULimit, old.MemoryLimitMB = 0.25, 128
	if err := sb.ApplyPodLimits(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	var sent struct{ NanoCpus, Memory int64 }
	select {
	case body := <-updates:
		if err := json.Unmarshal([]byte(body), &sent); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("no limits were sent to the engine")
	}
	if sent.NanoCpus != 5e8 || sent.Memory != 256<<20 {
		t.Errorf("sent %d nano CPUs, %d bytes; want the stored 0.5 CPUs, 256 MiB", sent.NanoCpus, sent.Memory)
	}
}

// TestSandboxKnowsTheQuotas: a user's quota is that in the store, and counts what already
// ran when the server started.
func TestSandboxKnowsTheQuotas(t *testing.T) {
	ctx := context.Background()
	pod := model.Pod{ID: "p", Slug: "p", OwnerUserID: "u", CreatedBy: "u", CPULimit: 1.5}
	other := model.Pod{ID: "o", Slug: "o", OwnerUserID: "u", CreatedBy: "u", CPULimit: 1}
	for _, tc := range []struct {
		name    string
		running []model.Pod
		quota   float64
		refused bool
	}{
		{"alone, within it", []model.Pod{pod}, 2, false},
		{"alone, over it", []model.Pod{pod}, 1.25, true},
		{"over it with the other", []model.Pod{pod, other}, 2, true},
		{"within it with the other", []model.Pod{pod, other}, 2.5, false},
	} {
		sb, st, _, _ := newTestSandbox(t, tc.running...)
		if _, err := st.UpdateUserAdmin(ctx, model.User{ID: "u", Role: model.UserRoleUser, MaxTotalCPUs: tc.quota}); err != nil {
			t.Fatal(err)
		}
		if err := sb.ApplyPodLimits(ctx, pod); errors.Is(err, model.ErrUserQuotaExceeded) != tc.refused || (err != nil && !tc.refused) {
			t.Errorf("%s: %v, want refused %v", tc.name, err, tc.refused)
		}
	}
}

// TestSandboxHasTheKeys: an encrypted Pod can start while the server's vault has its key.
func TestSandboxHasTheKeys(t *testing.T) {
	pod := model.Pod{ID: "p", Slug: "p", OwnerUserID: "u", CreatedBy: "u", Encrypted: true}
	sb, _, vt, _ := newTestSandbox(t, pod)
	if err := sb.EnsurePodResources(context.Background(), pod); !errors.Is(err, model.ErrPodLocked) {
		t.Errorf("locked: %v", err)
	}
	vt.UnlockPodWithDEK(pod, make([]byte, 32))
	// The engine of the test cannot start it, but it is asked to.
	if err := sb.EnsurePodResources(context.Background(), pod); errors.Is(err, model.ErrPodLocked) {
		t.Errorf("unlocked: %v", err)
	}
}
