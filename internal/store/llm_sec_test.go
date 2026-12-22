package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestSecRegression_UserLLMGrantsTableDoesNotGrantInStage1 confirms that
// inserting a row directly into user_llm_grants does not accidentally expose
// another user's model via ListAccessibleLLMModels or GetAccessibleLLMModel in
// Stage 1, and verifies HasSealedLLMEndpoints reflects sealed rows accurately.
func TestSecRegression_UserLLMGrantsTableDoesNotGrantInStage1(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "grants.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	has, err := st.HasSealedLLMEndpoints(ctx)
	if err != nil || has {
		t.Fatalf("empty DB HasSealedLLMEndpoints = %v, %v; want false, nil", has, err)
	}

	admin, _ := st.CreateUser(ctx, model.User{ID: "admin-1", Username: "admin", Role: model.UserRoleAdmin})
	bob, _ := st.CreateUser(ctx, model.User{ID: "bob-1", Username: "bob", Role: model.UserRoleUser})

	ep, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID: admin.ID,
		Name:        "Admin Local",
		BaseURL:     "http://127.0.0.1:8080/v1",
		APIKeyEnc:   "enc:sec:v1:sealed",
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateLLMEndpoint: %v", err)
	}
	has, err = st.HasSealedLLMEndpoints(ctx)
	if err != nil || !has {
		t.Fatalf("expected HasSealedLLMEndpoints = true after creating sealed endpoint, got %v, %v", has, err)
	}

	m, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:  ep.ID,
		OwnerUserID: admin.ID,
		ModelID:     "admin-model",
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateLLMModel: %v", err)
	}

	// Manually insert a user_llm_grants row for bob.
	_, err = st.db.ExecContext(ctx,
		`INSERT INTO user_llm_grants (id, grantee_user_id, grantor_user_id, llm_model_id, created_at) VALUES (?,?,?,?,?)`,
		"grant-1", bob.ID, admin.ID, m.ID, toNanos(time.Now().UTC()),
	)
	if err != nil {
		t.Fatalf("insert user_llm_grants: %v", err)
	}

	list, err := st.ListAccessibleLLMModels(ctx, bob.ID)
	if err != nil {
		t.Fatalf("ListAccessibleLLMModels: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("Stage 1 must not grant access from user_llm_grants, got %d models", len(list))
	}
	if _, err := st.GetAccessibleLLMModel(ctx, bob.ID, m.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stage 1 GetAccessibleLLMModel must return ErrNotFound for grant row, got %v", err)
	}
}
