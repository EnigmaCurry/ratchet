package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestSecRegression_UserLLMGrantsAndAtomicCaps verifies:
//  1. Valid user_llm_grants (grantor == model owner) grants use access via
//     ListAccessibleLLMModels and GetAccessibleLLMModel (Granted=true), while
//     forged grants (grantor != owner) are ignored and owner-only CRUD remains
//     strictly isolated (ErrNotFound).
//  2. HasSealedLLMEndpoints reflects sealed rows accurately.
//  3. CreateLLMEndpointWithLimit and CreateLLMModelWithLimit enforce caps
//     atomically inside a transaction under concurrent callers.
func TestSecRegression_UserLLMGrantsAndAtomicCaps(t *testing.T) {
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
	mallory, _ := st.CreateUser(ctx, model.User{ID: "mallory-1", Username: "mallory", Role: model.UserRoleUser})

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

	// Forged grant where grantor_user_id != model owner MUST NOT grant access.
	_, err = st.db.ExecContext(ctx,
		`INSERT INTO user_llm_grants (id, grantee_user_id, grantor_user_id, llm_model_id, created_at) VALUES (?,?,?,?,?)`,
		"forged-grant", mallory.ID, mallory.ID, m.ID, toNanos(time.Now().UTC()),
	)
	if err != nil {
		t.Fatalf("insert forged grant: %v", err)
	}
	if list, err := st.ListAccessibleLLMModels(ctx, mallory.ID); err != nil || len(list) != 0 {
		t.Fatalf("forged grant must not expose model, got %+v err=%v", list, err)
	}
	if _, err := st.GetAccessibleLLMModel(ctx, mallory.ID, m.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("forged grant GetAccessibleLLMModel expected ErrNotFound, got %v", err)
	}

	// Legitimate owner grant via GrantLLMModel exposes model for use only (not CRUD).
	if _, err := st.GrantLLMModel(ctx, bob.ID, admin.ID, m.ID); err != nil {
		t.Fatalf("GrantLLMModel: %v", err)
	}
	list, err := st.ListAccessibleLLMModels(ctx, bob.ID)
	if err != nil || len(list) != 1 || !list[0].Granted || list[0].GrantorUserID != admin.ID || list[0].Model.ID != m.ID {
		t.Fatalf("ListAccessibleLLMModels for grantee unexpected: %+v err=%v", list, err)
	}
	acc, err := st.GetAccessibleLLMModel(ctx, bob.ID, m.ID)
	if err != nil || !acc.Granted || acc.Model.ID != m.ID {
		t.Fatalf("GetAccessibleLLMModel for grantee unexpected: %+v err=%v", acc, err)
	}
	// Owner-scoped lookups MUST still deny Bob.
	if _, err := st.GetLLMEndpointForOwner(ctx, bob.ID, ep.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("grantee GetLLMEndpointForOwner must fail with ErrNotFound, got %v", err)
	}
	if _, err := st.GetLLMModelForOwner(ctx, bob.ID, m.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("grantee GetLLMModelForOwner must fail with ErrNotFound, got %v", err)
	}

	// Atomic endpoint cap enforcement under concurrency.
	const epCap = 5
	var epOK, epLimited atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, cerr := st.CreateLLMEndpointWithLimit(ctx, model.LLMEndpoint{
				OwnerUserID: bob.ID,
				Name:        fmt.Sprintf("bob-ep-%d", i),
				BaseURL:     "https://api.example.com/v1",
				Enabled:     true,
			}, epCap)
			if cerr == nil {
				epOK.Add(1)
			} else if errors.Is(cerr, ErrLLMLimitReached) {
				epLimited.Add(1)
			}
		}()
	}
	wg.Wait()
	bobEps, _ := st.ListLLMEndpointsByOwner(ctx, bob.ID)
	if len(bobEps) != epCap || epOK.Load() != epCap || epLimited.Load() != 11 {
		t.Fatalf("atomic endpoint cap violated: count=%d ok=%d limited=%d", len(bobEps), epOK.Load(), epLimited.Load())
	}

	// Atomic model cap enforcement under concurrency.
	const modelCap = 4
	var mOK, mLimited atomic.Int32
	for i := 0; i < 12; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, cerr := st.CreateLLMModelWithLimit(ctx, model.LLMModel{
				EndpointID:  bobEps[0].ID,
				OwnerUserID: bob.ID,
				ModelID:     fmt.Sprintf("m-%d", i),
				Enabled:     true,
			}, modelCap)
			if cerr == nil {
				mOK.Add(1)
			} else if errors.Is(cerr, ErrLLMLimitReached) {
				mLimited.Add(1)
			}
		}()
	}
	wg.Wait()
	bobModels, _ := st.ListLLMModelsByEndpoint(ctx, bobEps[0].ID)
	if len(bobModels) != modelCap || mOK.Load() != modelCap || mLimited.Load() != 8 {
		t.Fatalf("atomic model cap violated: count=%d ok=%d limited=%d", len(bobModels), mOK.Load(), mLimited.Load())
	}
}
