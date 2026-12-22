package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestLLMEndpointsModelsCRUDCascadeAndIsolation(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	alice, err := st.CreateUser(ctx, model.User{
		ID:       "user-alice",
		Username: "alice",
		Role:     model.UserRoleAdmin,
	})
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	bob, err := st.CreateUser(ctx, model.User{
		ID:                       "user-bob",
		Username:                 "bob",
		Role:                     model.UserRoleUser,
		AllowPrivateLLMEndpoints: true,
	})
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}
	if !bob.AllowPrivateLLMEndpoints {
		t.Fatalf("expected bob.AllowPrivateLLMEndpoints=true")
	}
	gotBob, err := st.GetUser(ctx, bob.ID)
	if err != nil || !gotBob.AllowPrivateLLMEndpoints {
		t.Fatalf("GetUser bob AllowPrivateLLMEndpoints = %v, err = %v", gotBob.AllowPrivateLLMEndpoints, err)
	}
	gotBob.AllowPrivateLLMEndpoints = false
	updatedBob, err := st.UpdateUserAdmin(ctx, gotBob)
	if err != nil || updatedBob.AllowPrivateLLMEndpoints {
		t.Fatalf("UpdateUserAdmin clear AllowPrivateLLMEndpoints failed: %v, %+v", err, updatedBob)
	}

	// Create endpoint for Alice.
	ep, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID: alice.ID,
		Name:        "Local Bifrost",
		BaseURL:     "http://127.0.0.1:8080/v1/",
		APIKeyEnc:   "enc:sec:v1:abc",
		APIKeyHint:  "sk-…1234",
		HeaderNames: []string{"X-Org"},
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateLLMEndpoint: %v", err)
	}
	if ep.BaseURL != "http://127.0.0.1:8080/v1" {
		t.Fatalf("trailing slash not trimmed: %q", ep.BaseURL)
	}
	if !ep.HasAPIKey || ep.APIType != model.LLMAPITypeOpenAIChat {
		t.Fatalf("unexpected defaults: %+v", ep)
	}

	// Cross-tenant isolation: Bob cannot fetch or update Alice's endpoint.
	if _, err := st.GetLLMEndpointForOwner(ctx, bob.ID, ep.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for bob accessing alice's endpoint, got %v", err)
	}
	if err := st.DeleteLLMEndpoint(ctx, bob.ID, ep.ID, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for bob deleting alice's endpoint, got %v", err)
	}

	// Create two models under Alice's endpoint.
	m1, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:    ep.ID,
		OwnerUserID:   alice.ID,
		ModelID:       "qwen-35b",
		DisplayName:   "Qwen 35B",
		ContextWindow: 131072,
		MaxTokens:     8192,
		SupportsTools: true,
		Enabled:       true,
	})
	if err != nil {
		t.Fatalf("CreateLLMModel m1: %v", err)
	}
	m2, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:     ep.ID,
		OwnerUserID:    alice.ID,
		ModelID:        "qwen-vl",
		SupportsTools:  true,
		SupportsVision: true,
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("CreateLLMModel m2: %v", err)
	}
	if m2.DisplayName != "qwen-vl" {
		t.Fatalf("expected display_name to default to model_id, got %q", m2.DisplayName)
	}

	// Duplicate (endpoint_id, model_id) fails cleanly.
	if _, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:  ep.ID,
		OwnerUserID: alice.ID,
		ModelID:     "qwen-35b",
		Enabled:     true,
	}); err == nil {
		t.Fatalf("expected duplicate model error")
	}

	// Bob cannot create a model on Alice's endpoint.
	if _, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:  ep.ID,
		OwnerUserID: bob.ID,
		ModelID:     "hijack",
		Enabled:     true,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for bob creating model on alice's endpoint, got %v", err)
	}

	// Accessible models seam.
	accessible, err := st.ListAccessibleLLMModels(ctx, alice.ID)
	if err != nil || len(accessible) != 2 {
		t.Fatalf("ListAccessibleLLMModels alice = %d, err = %v", len(accessible), err)
	}
	bobAccessible, err := st.ListAccessibleLLMModels(ctx, bob.ID)
	if err != nil || len(bobAccessible) != 0 {
		t.Fatalf("ListAccessibleLLMModels bob = %d, err = %v", len(bobAccessible), err)
	}
	if _, err := st.GetAccessibleLLMModel(ctx, bob.ID, m1.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetAccessibleLLMModel bob on alice's model should be ErrNotFound, got %v", err)
	}

	// Set Alice's default model and verify it preserves other user_settings fields.
	if err := st.UpsertUserSettings(ctx, model.UserSettings{
		User:       alice.ID,
		ImageModel: "gpt-image-1",
	}); err != nil {
		t.Fatalf("UpsertUserSettings: %v", err)
	}
	if err := st.SetUserDefaultLLMModel(ctx, alice.ID, m1.ID); err != nil {
		t.Fatalf("SetUserDefaultLLMModel: %v", err)
	}
	if err := st.SetUserDefaultVisionLLMModel(ctx, alice.ID, m2.ID); err != nil {
		t.Fatalf("SetUserDefaultVisionLLMModel: %v", err)
	}
	// UpsertUserSettings (without LLM default fields) must never wipe LLM defaults.
	if err := st.UpsertUserSettings(ctx, model.UserSettings{
		User:          alice.ID,
		ImageModel:    "gpt-image-1",
		PushPrefsJSON: `{"enabled":true}`,
	}); err != nil {
		t.Fatalf("UpsertUserSettings after setting LLM defaults: %v", err)
	}
	us, err := st.GetUserSettings(ctx, alice.ID)
	if err != nil || us == nil || us.DefaultLLMModelID != m1.ID || us.DefaultVisionLLMModelID != m2.ID || us.ImageModel != "gpt-image-1" || us.PushPrefsJSON != `{"enabled":true}` {
		t.Fatalf("unexpected user_settings after SetUserDefaultLLMModel + UpsertUserSettings: %+v, err=%v", us, err)
	}

	// Create a pod and bots referencing m1 & m2.
	pod, err := st.CreatePod(ctx, model.Pod{
		OwnerUserID: alice.ID,
		CreatedBy:   alice.ID,
		Slug:        "dev",
		DisplayName: "Dev",
	})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot1, err := st.CreateBot(ctx, model.Bot{
		PodID:            pod.ID,
		Name:             "coder",
		DisplayName:      "Coder",
		LLMModelID:       m1.ID,
		VisionLLMModelID: m2.ID,
	})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}
	if bot1.LLMModelID != m1.ID || bot1.VisionLLMModelID != m2.ID {
		t.Fatalf("bot LLM model IDs did not round-trip: %+v", bot1)
	}
	refs, err := st.ListBotsUsingLLMModel(ctx, alice.ID, m1.ID)
	if err != nil || len(refs) != 1 || !refs[0].UsesChat || refs[0].UsesVision {
		t.Fatalf("ListBotsUsingLLMModel m1 = %+v, err=%v", refs, err)
	}

	// Test result persistence.
	vis := true
	if err := st.UpdateLLMModelTestResult(ctx, m1.ID, model.LLMTestStatusOK, `{"status":"ok"}`, nil, &vis, time.Now().UTC()); err != nil {
		t.Fatalf("UpdateLLMModelTestResult: %v", err)
	}
	m1Got, err := st.GetLLMModel(ctx, m1.ID)
	if err != nil || m1Got.LastTestStatus != model.LLMTestStatusOK || !m1Got.SupportsVision {
		t.Fatalf("model test result not persisted: %+v, err=%v", m1Got, err)
	}

	// Deleting m1 with resetBots=false clears default_llm_model_id but leaves bot1.LLMModelID intact (fail closed).
	if err := st.DeleteLLMModel(ctx, alice.ID, m1.ID, false); err != nil {
		t.Fatalf("DeleteLLMModel(resetBots=false): %v", err)
	}
	us, _ = st.GetUserSettings(ctx, alice.ID)
	if us.DefaultLLMModelID != "" {
		t.Fatalf("expected default_llm_model_id cleared on delete, got %q", us.DefaultLLMModelID)
	}
	bot1After, _ := st.GetBot(ctx, bot1.ID)
	if bot1After.LLMModelID != m1.ID {
		t.Fatalf("expected bot1.LLMModelID to remain %q when resetBots=false, got %q", m1.ID, bot1After.LLMModelID)
	}

	// Deleting endpoint with resetBots=true cascades m2 and clears bot1.VisionLLMModelID.
	if err := st.DeleteLLMEndpoint(ctx, alice.ID, ep.ID, true); err != nil {
		t.Fatalf("DeleteLLMEndpoint(resetBots=true): %v", err)
	}
	if _, err := st.GetLLMModel(ctx, m2.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected m2 cascaded on endpoint delete, got %v", err)
	}
	bot1Final, _ := st.GetBot(ctx, bot1.ID)
	if bot1Final.VisionLLMModelID != "" {
		t.Fatalf("expected bot1.VisionLLMModelID reset to empty, got %q", bot1Final.VisionLLMModelID)
	}

	// First active admin helper.
	adm, err := st.GetFirstActiveAdmin(ctx)
	if err != nil || adm.ID != alice.ID {
		t.Fatalf("GetFirstActiveAdmin = %+v, err=%v", adm, err)
	}

	// Legacy unowned pod usage & reset queries cover active admins but NOT non-admins.
	epLeg, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID: alice.ID,
		Name:        "Admin Legacy EP",
		BaseURL:     "http://127.0.0.1:8080/v1",
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateLLMEndpoint legacy: %v", err)
	}
	mLeg, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:  epLeg.ID,
		OwnerUserID: alice.ID,
		ModelID:     "legacy-admin-model",
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateLLMModel legacy: %v", err)
	}
	legPod, err := st.CreatePod(ctx, model.Pod{Slug: "legacy-unowned", DisplayName: "Legacy Unowned"})
	if err != nil {
		t.Fatalf("CreatePod legacy: %v", err)
	}
	legBot, err := st.CreateBot(ctx, model.Bot{
		PodID:            legPod.ID,
		Name:             "legbot",
		LLMModelID:       mLeg.ID,
		VisionLLMModelID: mLeg.ID,
	})
	if err != nil {
		t.Fatalf("CreateBot legacy: %v", err)
	}

	// Admin sees the legacy pod bot in both model and endpoint usage lists.
	mRefs, err := st.ListBotsUsingLLMModel(ctx, alice.ID, mLeg.ID)
	if err != nil || len(mRefs) != 1 || mRefs[0].BotID != legBot.ID {
		t.Fatalf("admin ListBotsUsingLLMModel missed legacy pod bot: %+v err=%v", mRefs, err)
	}
	eRefs, err := st.ListBotsUsingLLMEndpoint(ctx, alice.ID, epLeg.ID)
	if err != nil || len(eRefs) != 1 || eRefs[0].BotID != legBot.ID {
		t.Fatalf("admin ListBotsUsingLLMEndpoint missed legacy pod bot: %+v err=%v", eRefs, err)
	}
	// Non-admin bob must NOT see legacy pod bot.
	bobRefs, err := st.ListBotsUsingLLMModel(ctx, bob.ID, mLeg.ID)
	if err != nil || len(bobRefs) != 0 {
		t.Fatalf("non-admin must not see legacy pod bots: %+v err=%v", bobRefs, err)
	}
	// Admin DeleteLLMModel(resetBots=true) resets the legacy pod bot cleanly.
	if err := st.DeleteLLMModel(ctx, alice.ID, mLeg.ID, true); err != nil {
		t.Fatalf("admin DeleteLLMModel(resetBots=true) on legacy pod: %v", err)
	}
	legBotAfter, _ := st.GetBot(ctx, legBot.ID)
	if legBotAfter.LLMModelID != "" || legBotAfter.VisionLLMModelID != "" {
		t.Fatalf("expected legacy pod bot model IDs reset, got %q / %q", legBotAfter.LLMModelID, legBotAfter.VisionLLMModelID)
	}
}
