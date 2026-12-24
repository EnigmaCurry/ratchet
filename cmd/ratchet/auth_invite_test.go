package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

func TestRunAuthInviteWithDefaultAndVisionModels(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "ratchet.db")
	t.Setenv("RATCHET_DATA_DIR", dir)
	t.Setenv("RATCHET_DB_PATH", dbPath)
	t.Setenv("RATCHET_PUBLIC_URL", "https://ratchet.example.com")

	ctx := context.Background()
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	admin, _ := st.CreateUser(ctx, model.User{ID: "adm-inv", Username: "admin", Role: model.UserRoleAdmin})
	ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "Local", BaseURL: "http://127.0.0.1:8080/v1", Enabled: true})
	chatM, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: ep.ID, OwnerUserID: admin.ID, ModelID: "qwen-35b", DisplayName: "Qwen Chat", Enabled: true})
	visM, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: ep.ID, OwnerUserID: admin.ID, ModelID: "qwen-vl", DisplayName: "Qwen Vision", SupportsVision: true, Enabled: true})
	disM, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: ep.ID, OwnerUserID: admin.ID, ModelID: "off-m", Enabled: false})
	_ = st.Close()

	// Disabled model must be rejected.
	if rc := runAuth([]string{"invite", "--default-model", disM.ID}); rc == 0 {
		t.Fatalf("expected non-zero exit for disabled --default-model")
	}

	// Valid default + vision models stored on invite with grantor's user ID in InvitedBy.
	if rc := runAuth([]string{"invite", "--username", "alice", "--default-model", "qwen-35b", "--vision-model", visM.ID}); rc != 0 {
		t.Fatalf("runAuth invite with models exited %d", rc)
	}
	st, _ = store.Open(dbPath)
	defer st.Close()
	pending, _ := st.ListPendingBootstrapTokens(ctx, time.Now().UTC())
	if len(pending) != 1 {
		t.Fatalf("expected 1 invite, got %d", len(pending))
	}
	inv := pending[0]
	if inv.InvitedBy != admin.ID || inv.GrantedLLMModelID != chatM.ID || inv.GrantedVisionLLMModelID != visM.ID {
		t.Fatalf("unexpected invite grant refs: %+v", inv)
	}
}

func TestRunAuthInviteAndUsers(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "ratchet.db")
	t.Setenv("RATCHET_DB_PATH", dbPath)
	t.Setenv("RATCHET_PUBLIC_URL", "https://ratchet.example.com")

	for _, quota := range [][]string{{"--max-cpus", "8193"}, {"--max-memory-mb", "67108865"}} {
		if rc := runAuth(append([]string{"invite", "--username", "eve"}, quota...)); rc == 0 {
			t.Errorf("a quota out of range is accepted: %v", quota)
		}
	}
	if rc := runAuth([]string{
		"invite",
		"--username", "bob",
		"--role", "user",
		"--ttl", "12h",
		"--max-pods", "4",
		"--max-running-pods", "2",
		"--max-cpus", "4.0",
		"--max-memory-mb", "4096",
	}); rc != 0 {
		t.Fatalf("runAuth invite exited %d", rc)
	}

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	pending, err := st.ListPendingBootstrapTokens(context.Background(), time.Now().UTC())
	if err != nil {
		t.Fatalf("ListPendingBootstrapTokens: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending invite, got %d", len(pending))
	}
	inv := pending[0]
	if inv.Purpose != "invite" || inv.User != "bob" || inv.Role != "user" || inv.MaxPods != 4 || inv.MaxRunningPods != 2 || inv.MaxTotalCPUs != 4.0 || inv.MaxTotalMemoryMB != 4096 {
		t.Fatalf("unexpected invite stored: %+v", inv)
	}

	if rc := runAuth([]string{"users"}); rc != 0 {
		t.Fatalf("runAuth users exited %d", rc)
	}
}
