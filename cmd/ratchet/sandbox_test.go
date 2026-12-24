package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// TestSandboxReadsStoredLimits: a container gets the limits that are in the store, not those
// of a caller that read the Pod before they were saved.
func TestSandboxReadsStoredLimits(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.EnsureUser(ctx, "u", "u", model.UserRoleUser); err != nil {
		t.Fatal(err)
	}
	pod, err := st.CreatePod(ctx, model.Pod{ID: "p", Slug: "p", OwnerUserID: "u", CreatedBy: "u", CPULimit: 0.5, MemoryLimitMB: 256})
	if err != nil {
		t.Fatal(err)
	}

	updates := make(chan string, 10)
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/json") && !strings.HasSuffix(r.URL.Path, "/containers/json"):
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
	defer engine.Close()
	sb, err := newSandbox(config.Config{DataDir: t.TempDir(), DockerHost: "tcp://" + engine.Listener.Addr().String()}, st, vault.New())
	if err != nil {
		t.Fatal(err)
	}

	old := pod
	old.CPULimit, old.MemoryLimitMB = 0.25, 128
	if err := sb.ApplyPodLimits(ctx, old); err != nil {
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
