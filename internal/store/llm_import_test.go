package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
)

func TestImportLegacyLLMEnvUpgradeIdempotencyGrantsAndBotMapping(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "ratchet.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(dir, "auth", "secrets.key"))

	// Seed an existing pre-Stage-2 install: admin + non-admin user + pods + bots
	// with matching default, matching vision, and unmatched custom bots.model.
	admin, _ := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})
	bob, _ := st.CreateUser(ctx, model.User{ID: "u-bob", Username: "bob", Role: model.UserRoleUser})

	adminPod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: admin.ID, CreatedBy: admin.ID, Slug: "admin-pod"})
	botDefault, _ := st.CreateBot(ctx, model.Bot{PodID: adminPod.ID, Name: "b-def", Model: "Qwen4-35B-A3B"})
	botVisionMatch, _ := st.CreateBot(ctx, model.Bot{PodID: adminPod.ID, Name: "b-vis", Model: "Qwen4-35B-A3B", VisionModel: "Qwen2.5-VL-7B"})
	botUnmatched, _ := st.CreateBot(ctx, model.Bot{PodID: adminPod.ID, Name: "b-custom", Model: "totally-different-model"})

	bobPod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: bob.ID, CreatedBy: bob.ID, Slug: "bob-pod"})
	_, _ = st.CreateBot(ctx, model.Bot{PodID: bobPod.ID, Name: "bob-bot", Model: "Qwen4-35B-A3B"})

	legacy := config.LegacyLLMEnv{
		BaseURL:       "http://bifrost:8080/v1",
		APIKey:        "Bearer sk-legacy-secret-998877",
		DefaultModel:  "Qwen4-35B-A3B",
		VisionModel:   "Qwen2.5-VL-7B",
		MaxConcurrent: 2,
		MaxTokens:     12000,
		SetVars:       []string{"RATCHET_LLM_BASE_URL", "RATCHET_LLM_API_KEY", "RATCHET_LLM_DEFAULT_MODEL", "RATCHET_LLM_VISION_MODEL"},
	}

	// First startup import.
	res, err := st.ImportLegacyLLMEnv(ctx, sealer, legacy)
	if err != nil {
		t.Fatalf("ImportLegacyLLMEnv: %v", err)
	}
	if res.Skipped {
		t.Fatalf("expected import to run, got skipped: %+v", res)
	}
	if res.AdminUserID != admin.ID || res.EndpointID == "" || res.DefaultModelID == "" || res.VisionModelID == "" {
		t.Fatalf("unexpected import IDs: %+v", res)
	}
	if res.GrantedUsers != 1 {
		t.Fatalf("expected 1 granted non-admin user (bob), got %d", res.GrantedUsers)
	}
	if res.MappedBots != 1 {
		t.Fatalf("expected 1 mapped bot field (botVisionMatch.VisionLLMModelID), got %d", res.MappedBots)
	}
	if len(res.UnmatchedBots) != 1 || res.UnmatchedBots[0].BotID != botUnmatched.ID || !res.UnmatchedBots[0].NoticeWritten {
		t.Fatalf("expected 1 unmatched bot with visible notice, got %+v", res.UnmatchedBots)
	}

	// Verify API key sealed at rest (not plaintext) and opens with EndpointAAD.
	ep, err := st.GetLLMEndpoint(ctx, res.EndpointID)
	if err != nil {
		t.Fatalf("GetLLMEndpoint: %v", err)
	}
	if ep.MaxConcurrent != 2 || ep.BaseURL != "http://bifrost:8080/v1" || !strings.HasPrefix(ep.APIKeyEnc, "enc:sec:v1:") {
		t.Fatalf("imported endpoint fields unexpected: %+v", ep)
	}
	if strings.Contains(ep.APIKeyEnc, "sk-legacy-secret-998877") {
		t.Fatalf("imported API key stored in plaintext!")
	}
	plainKey, err := sealer.Open(ep.APIKeyEnc, secrets.EndpointAAD(admin.ID, ep.ID, "api_key"))
	if err != nil || plainKey != "sk-legacy-secret-998877" {
		t.Fatalf("sealer.Open imported key = %q, err=%v", plainKey, err)
	}

	// Verify default model carries MaxTokens=12000 and both admin & bob have it as default.
	defM, _ := st.GetLLMModel(ctx, res.DefaultModelID)
	if defM.MaxTokens != 12000 || defM.ModelID != "Qwen4-35B-A3B" {
		t.Fatalf("imported default model unexpected: %+v", defM)
	}
	for _, uid := range []string{admin.ID, bob.ID} {
		us, err := st.GetUserSettings(ctx, uid)
		if err != nil || us == nil || us.DefaultLLMModelID != res.DefaultModelID {
			t.Fatalf("user %s default_llm_model_id = %+v err=%v, want %q", uid, us, err, res.DefaultModelID)
		}
		if us.DefaultVisionLLMModelID != res.VisionModelID {
			t.Fatalf("user %s default_vision_llm_model_id = %q, want %q (B-D3)", uid, us.DefaultVisionLLMModelID, res.VisionModelID)
		}
		acc, err := st.GetAccessibleLLMModel(ctx, uid, res.DefaultModelID)
		if err != nil || acc == nil || !acc.Model.Enabled || !acc.Endpoint.Enabled {
			t.Fatalf("user %s cannot access imported default model: %+v err=%v", uid, acc, err)
		}
	}

	// Verify bot mappings:
	// - botDefault stays "" (follows Account Default)
	// - botVisionMatch gets VisionLLMModelID == res.VisionModelID
	// - botUnmatched stays "" (Account Default) with a visible migration notice in its messages
	bDefAfter, _ := st.GetBot(ctx, botDefault.ID)
	if bDefAfter.LLMModelID != "" {
		t.Fatalf("botDefault should stay on Account Default, got %q", bDefAfter.LLMModelID)
	}
	bVisAfter, _ := st.GetBot(ctx, botVisionMatch.ID)
	if bVisAfter.VisionLLMModelID != res.VisionModelID {
		t.Fatalf("botVisionMatch.VisionLLMModelID = %q, want %q", bVisAfter.VisionLLMModelID, res.VisionModelID)
	}
	bUnmAfter, _ := st.GetBot(ctx, botUnmatched.ID)
	if bUnmAfter.LLMModelID != "" {
		t.Fatalf("botUnmatched must fall back to Account Default (\"\"), got %q", bUnmAfter.LLMModelID)
	}
	msgs, _ := st.ListMessages(ctx, botUnmatched.ID, 0, 10)
	if len(msgs) != 1 || msgs[0].EventType != model.EventErrorNotice || !strings.Contains(msgs[0].Content, "totally-different-model") {
		t.Fatalf("expected visible migration notice on unmatched bot, got %+v", msgs)
	}

	// Second start is a strict no-op (even if env changes!).
	res2, err := st.ImportLegacyLLMEnv(ctx, sealer, config.LegacyLLMEnv{
		BaseURL:      "http://other:9999/v1",
		DefaultModel: "other-model",
	})
	if err != nil || !res2.Skipped || res2.Reason != "already imported" {
		t.Fatalf("second ImportLegacyLLMEnv must be no-op, got %+v err=%v", res2, err)
	}
	epCount, modelCount, _ := st.CountLLMEndpointsAndModels(ctx)
	if epCount != 1 || modelCount != 2 {
		t.Fatalf("second start duplicated rows: endpoints=%d models=%d", epCount, modelCount)
	}
}

func TestImportLegacyLLMEnvUpgradeWithEnvUnsetAndFreshInstall(t *testing.T) {
	ctx := context.Background()

	// 1. Fresh install (0 users, env unset): skipped, marker NOT stamped.
	stFresh, err := Open(filepath.Join(t.TempDir(), "fresh.db"))
	if err != nil {
		t.Fatalf("Open fresh: %v", err)
	}
	defer stFresh.Close()
	resFresh, err := stFresh.ImportLegacyLLMEnv(ctx, nil, config.LegacyLLMEnv{})
	if err != nil || !resFresh.Skipped {
		t.Fatalf("fresh install expected skipped, got %+v err=%v", resFresh, err)
	}
	if done, _ := stFresh.HasMigration(ctx, MigrationLLMEnvBootstrapImport); done {
		t.Fatalf("fresh install with env unset must NOT stamp migration marker")
	}

	// 2. B-D1c: Start with env unset on existing DB MUST NOT stamp the marker,
	//    so a subsequent start WITH legacy env still runs the one-time import.
	dir := t.TempDir()
	stUp, err := Open(filepath.Join(dir, "upgrade-noenv.db"))
	if err != nil {
		t.Fatalf("Open upgrade-noenv: %v", err)
	}
	defer stUp.Close()
	sealer := secrets.NewFileSealer(filepath.Join(dir, "auth", "secrets.key"))
	admin, _ := stUp.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})
	pod, _ := stUp.CreatePod(ctx, model.Pod{OwnerUserID: admin.ID, CreatedBy: admin.ID, Slug: "p"})
	_, _ = stUp.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "b", Model: "old-local-model"})

	resUp, err := stUp.ImportLegacyLLMEnv(ctx, sealer, config.LegacyLLMEnv{})
	if err != nil || !resUp.Skipped {
		t.Fatalf("upgrade with env unset unexpected: %+v err=%v", resUp, err)
	}
	if done, _ := stUp.HasMigration(ctx, MigrationLLMEnvBootstrapImport); done {
		t.Fatalf("B-D1c violation: start with no legacy env must NOT stamp import marker")
	}
	epCount, modelCount, _ := stUp.CountLLMEndpointsAndModels(ctx)
	if epCount != 0 || modelCount != 0 {
		t.Fatalf("expected 0 endpoints/models when env unset, got %d/%d", epCount, modelCount)
	}
	us, _ := stUp.GetUserSettings(ctx, admin.ID)
	if us != nil && us.DefaultLLMModelID != "" {
		t.Fatalf("expected empty default_llm_model_id when env unset, got %q", us.DefaultLLMModelID)
	}

	// Now restart WITH legacy env set (and unset MaxConcurrent/MaxTokens -> Nit1 effective defaults 1 and 16384).
	resLater, err := stUp.ImportLegacyLLMEnv(ctx, sealer, config.LegacyLLMEnv{
		BaseURL:      "http://bifrost:8080/v1",
		APIKey:       "sk-later-import-9999",
		DefaultModel: "Qwen4-35B-A3B",
	})
	if err != nil || resLater.Skipped || resLater.EndpointID == "" || resLater.DefaultModelID == "" {
		t.Fatalf("B-D1c: later start with legacy env must import, got %+v err=%v", resLater, err)
	}
	if done, _ := stUp.HasMigration(ctx, MigrationLLMEnvBootstrapImport); !done {
		t.Fatalf("migration marker must be stamped after real import")
	}
	ep, _ := stUp.GetLLMEndpoint(ctx, resLater.EndpointID)
	m, _ := stUp.GetLLMModel(ctx, resLater.DefaultModelID)
	if ep.MaxConcurrent != 1 {
		t.Fatalf("Nit1: unset RATCHET_LLM_MAX_CONCURRENT should import as effective default 1, got %d", ep.MaxConcurrent)
	}
	if m.MaxTokens != config.DefaultLLMMaxTokens {
		t.Fatalf("Nit1: unset RATCHET_LLM_MAX_TOKENS should import as effective default %d, got %d", config.DefaultLLMMaxTokens, m.MaxTokens)
	}
}

// TestImportLegacyLLMEnvPartialStage1PreservesDefaultsAndReusesEndpoint verifies
// B-D2: an existing endpoint in Stage 1 must NOT cause the legacy env import to
// skip; identical admin endpoints/models are reused, existing usable defaults
// are preserved, and users without a usable default receive grants + default.
func TestImportLegacyLLMEnvPartialStage1PreservesDefaultsAndReusesEndpoint(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "stage1-partial.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(dir, "auth", "secrets.key"))

	admin, _ := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})
	bob, _ := st.CreateUser(ctx, model.User{ID: "u-bob", Username: "bob", Role: model.UserRoleUser})
	carol, _ := st.CreateUser(ctx, model.User{ID: "u-carol", Username: "carol", Role: model.UserRoleUser})

	// Admin already configured the same endpoint URL + default model in Stage 1.
	existingEp, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID: admin.ID, Name: "Admin Local", BaseURL: "http://bifrost:8080/v1", MaxConcurrent: 2, Enabled: true,
	})
	existingM, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: existingEp.ID, OwnerUserID: admin.ID, ModelID: "Qwen4-35B-A3B", DisplayName: "My Qwen", Enabled: true,
	})
	_ = st.SetUserDefaultLLMModel(ctx, admin.ID, existingM.ID)

	// Carol already configured her own separate endpoint + default model.
	carolEp, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID: carol.ID, Name: "Carol Cloud", BaseURL: "https://api.example.com/v1", Enabled: true,
	})
	carolM, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: carolEp.ID, OwnerUserID: carol.ID, ModelID: "gpt-4o", DisplayName: "Carol GPT", Enabled: true,
	})
	_ = st.SetUserDefaultLLMModel(ctx, carol.ID, carolM.ID)

	// Bob relied on Stage 1 env fallback (no endpoints, no default).
	res, err := st.ImportLegacyLLMEnv(ctx, sealer, config.LegacyLLMEnv{
		BaseURL:      "http://bifrost:8080/v1/",
		APIKey:       "sk-legacy-partial-5555",
		DefaultModel: "Qwen4-35B-A3B",
		VisionModel:  "Qwen2.5-VL-7B",
	})
	if err != nil {
		t.Fatalf("ImportLegacyLLMEnv: %v", err)
	}
	if res.Skipped {
		t.Fatalf("B-D2 violation: import skipped because existing Stage 1 endpoints existed: %+v", res)
	}
	if res.EndpointID != existingEp.ID {
		t.Fatalf("B-D2: expected identical admin endpoint %s to be reused, got %s", existingEp.ID, res.EndpointID)
	}
	if res.DefaultModelID != existingM.ID {
		t.Fatalf("B-D2: expected identical admin model %s to be reused, got %s", existingM.ID, res.DefaultModelID)
	}
	if res.VisionModelID == "" {
		t.Fatalf("B-D3: expected vision model to be created on reused endpoint")
	}

	// Admin and Carol keep their existing chat defaults; Bob gets the granted default!
	usAdmin, _ := st.GetUserSettings(ctx, admin.ID)
	usCarol, _ := st.GetUserSettings(ctx, carol.ID)
	usBob, _ := st.GetUserSettings(ctx, bob.ID)
	if usAdmin.DefaultLLMModelID != existingM.ID {
		t.Fatalf("admin default changed unexpectedly: %q", usAdmin.DefaultLLMModelID)
	}
	if usCarol.DefaultLLMModelID != carolM.ID {
		t.Fatalf("B-D2: carol's existing default must be preserved, got %q want %q", usCarol.DefaultLLMModelID, carolM.ID)
	}
	if usBob.DefaultLLMModelID != existingM.ID {
		t.Fatalf("B-D2: bob (who had no default) must receive granted default %s, got %q", existingM.ID, usBob.DefaultLLMModelID)
	}
	// All three lacked a default vision model, so all three get the imported default vision model.
	for name, us := range map[string]*model.UserSettings{"admin": usAdmin, "carol": usCarol, "bob": usBob} {
		if us.DefaultVisionLLMModelID != res.VisionModelID {
			t.Fatalf("B-D3: %s default_vision_llm_model_id = %q, want %q", name, us.DefaultVisionLLMModelID, res.VisionModelID)
		}
	}
	// No duplicate endpoints were created (still 2: admin + carol).
	epCount, _, _ := st.CountLLMEndpointsAndModels(ctx)
	if epCount != 2 {
		t.Fatalf("B-D2: expected 2 endpoints total (no duplicate), got %d", epCount)
	}
}

// TestImportLegacyLLMEnvTransactionalRollbackH1 verifies H1: if a failure
// occurs mid-import after inserting llm_endpoints, the entire import rolls back
// atomically so no orphan endpoint is left behind to suppress retry on next start.
func TestImportLegacyLLMEnvTransactionalRollbackH1(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "ratchet.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(dir, "auth", "secrets.key"))
	_, _ = st.CreateUser(ctx, model.User{ID: "adm", Username: "adm", Role: model.UserRoleAdmin})

	// Inject a mid-import failure on llm_models insert.
	if _, err := st.db.ExecContext(ctx, `CREATE TRIGGER fail_model_insert BEFORE INSERT ON llm_models BEGIN SELECT RAISE(ABORT, 'injected mid-import failure'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	if _, err := st.ImportLegacyLLMEnv(ctx, sealer, config.LegacyLLMEnv{
		BaseURL:      "http://bifrost:8080/v1",
		APIKey:       "sk-tx-test-1234",
		DefaultModel: "qwen-35b",
	}); err == nil {
		t.Fatalf("expected error from injected mid-import failure")
	}
	epCount, modCount, err := st.CountLLMEndpointsAndModels(ctx)
	if err != nil {
		t.Fatalf("CountLLMEndpointsAndModels: %v", err)
	}
	if epCount != 0 || modCount != 0 {
		t.Fatalf("H1 violation: mid-import failure left partial rows (endpoints=%d, models=%d)", epCount, modCount)
	}
	if done, _ := st.HasMigration(ctx, MigrationLLMEnvBootstrapImport); done {
		t.Fatalf("H1 violation: migration marker stamped despite rollback")
	}

	// Remove trigger and confirm retry succeeds completely.
	if _, err := st.db.ExecContext(ctx, `DROP TRIGGER fail_model_insert`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	res, err := st.ImportLegacyLLMEnv(ctx, sealer, config.LegacyLLMEnv{
		BaseURL:      "http://bifrost:8080/v1",
		APIKey:       "sk-tx-test-1234",
		DefaultModel: "qwen-35b",
	})
	if err != nil || res.Skipped || res.EndpointID == "" || res.DefaultModelID == "" {
		t.Fatalf("retry after rollback failed: res=%+v err=%v", res, err)
	}
}
