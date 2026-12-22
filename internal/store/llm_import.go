package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
)

// MigrationLLMEnvBootstrapImport records that the one-time legacy
// RATCHET_LLM_* environment import has completed so subsequent startups never
// re-import from env.
const MigrationLLMEnvBootstrapImport = "llm.env_bootstrap_import"

// LegacyUnmatchedBot records an existing bot whose free-text legacy bots.model
// or bots.vision_model did not match any model on the imported endpoint and was
// routed to Account Default with a visible note.
type LegacyUnmatchedBot struct {
	PodID         string
	PodSlug       string
	BotID         string
	BotName       string
	LegacyModel   string
	LegacyVision  string
	NoticeWritten bool
}

// LegacyLLMImportResult summarizes one run of ImportLegacyLLMEnv.
type LegacyLLMImportResult struct {
	Skipped        bool
	Reason         string
	AdminUserID    string
	EndpointID     string
	DefaultModelID string
	VisionModelID  string
	GrantedUsers   int
	MappedBots     int
	UnmatchedBots  []LegacyUnmatchedBot
}

// ImportLegacyLLMEnv performs the one-time Stage 2 upgrade migration from
// daemon-level RATCHET_LLM_* environment variables into per-user database
// records:
//   - Idempotent via store_migrations marker `llm.env_bootstrap_import`, which
//     is stamped strictly when an import actually runs (never when legacy env
//     is absent or no users exist yet).
//   - If legacy.BaseURL is empty (fresh install or start without legacy env):
//     no-op; does NOT stamp the marker so a later start with legacy env can
//     still import.
//   - If legacy.BaseURL is set and at least one active admin exists:
//     runs atomically in a single transaction, reusing any identical existing
//     endpoint/model owned by that admin rather than duplicating, sealing the
//     API key at rest via sealer, carrying pre-Stage-2 effective defaults
//     (max_concurrent=1, max_tokens=16384 when unset), granting the imported
//     model(s) via user_llm_grants to all other existing users, setting
//     default_llm_model_id (and default_vision_llm_model_id when a vision model
//     was configured) ONLY for users lacking a usable default, mapping matching
//     bots.model / bots.vision_model overrides, and posting a visible notice on
//     unmatched overrides.
func (s *SQLiteStore) ImportLegacyLLMEnv(ctx context.Context, sealer *secrets.Sealer, legacy config.LegacyLLMEnv) (LegacyLLMImportResult, error) {
	done, err := s.HasMigration(ctx, MigrationLLMEnvBootstrapImport)
	if err != nil {
		return LegacyLLMImportResult{}, err
	}
	if done {
		return LegacyLLMImportResult{Skipped: true, Reason: "already imported"}, nil
	}

	// Do NOT stamp the migration marker when no legacy LLM URL is present:
	// a later startup with legacy env vars must still be able to import, while
	// fresh installs that never set legacy env vars never import.
	if strings.TrimSpace(legacy.BaseURL) == "" {
		return LegacyLLMImportResult{
			Skipped: true,
			Reason:  "no legacy LLM URL in environment",
		}, nil
	}

	users, err := s.ListUsers(ctx)
	if err != nil {
		return LegacyLLMImportResult{}, err
	}
	if len(users) == 0 {
		// Fresh install before any user exists: do not import or stamp marker.
		return LegacyLLMImportResult{Skipped: true, Reason: "no users yet"}, nil
	}

	admin, err := s.GetFirstActiveAdmin(ctx)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return LegacyLLMImportResult{Skipped: true, Reason: "no active admin user"}, nil
		}
		return LegacyLLMImportResult{}, err
	}

	epID := newUUID()
	var keyEnc, keyHint string
	rawKey := strings.TrimSpace(legacy.APIKey)
	if len(rawKey) >= 7 && strings.EqualFold(rawKey[:7], "bearer ") {
		rawKey = strings.TrimSpace(rawKey[7:])
	}
	if rawKey != "" {
		if sealer == nil {
			return LegacyLLMImportResult{}, fmt.Errorf("%w: secrets sealer required to import RATCHET_LLM_API_KEY", secrets.ErrKeyUnavailable)
		}
		enc, serr := sealer.Seal(rawKey, secrets.EndpointAAD(admin.ID, epID, "api_key"))
		if serr != nil {
			return LegacyLLMImportResult{}, serr
		}
		keyEnc = enc
		keyHint = secrets.MaskAPIKey(rawKey)
	}

	now := nowUTC()
	nowNs := toNanos(now)
	// Preserve pre-Stage-2 effective defaults: RATCHET_LLM_MAX_CONCURRENT
	// defaulted to 1 (never silently bump a public HTTPS endpoint to 4), and
	// RATCHET_LLM_MAX_TOKENS defaulted to config.DefaultLLMMaxTokens (16384).
	maxConc := legacy.MaxConcurrent
	if maxConc <= 0 {
		maxConc = 1
	}
	if maxConc > 64 {
		maxConc = 64
	}
	maxTok := legacy.MaxTokens
	if maxTok <= 0 {
		maxTok = config.DefaultLLMMaxTokens
	}

	defWireModel := strings.TrimSpace(legacy.DefaultModel)
	if defWireModel == "" {
		defWireModel = "Qwen4-35B-A3B"
	}
	visWireModel := strings.TrimSpace(legacy.VisionModel)

	bots, err := s.ListAllBots(ctx)
	if err != nil {
		return LegacyLLMImportResult{}, err
	}
	pods, err := s.ListPods(ctx)
	if err != nil {
		return LegacyLLMImportResult{}, err
	}
	podByID := make(map[string]model.Pod, len(pods))
	for _, p := range pods {
		podByID[p.ID] = p
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return LegacyLLMImportResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	// Re-check migration marker inside the transaction so a partial failure can
	// never leave partial rows behind or suppress retry on next start.
	var migExists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM store_migrations WHERE name = ?`, MigrationLLMEnvBootstrapImport).Scan(&migExists); err != nil {
		return LegacyLLMImportResult{}, err
	}
	if migExists > 0 {
		return LegacyLLMImportResult{Skipped: true, Reason: "already imported"}, nil
	}

	epBaseURL := strings.TrimRight(strings.TrimSpace(legacy.BaseURL), "/")
	// D2: If the first active admin already configured an identical endpoint
	// (same base URL + openai_chat), reuse it instead of duplicating.
	var existingEpID string
	err = tx.QueryRowContext(ctx,
		`SELECT id FROM llm_endpoints WHERE owner_user_id = ? AND lower(rtrim(base_url, '/')) = lower(?) AND api_type = ? AND enabled = 1 ORDER BY created_at ASC LIMIT 1`,
		admin.ID, epBaseURL, model.LLMAPITypeOpenAIChat,
	).Scan(&existingEpID)
	if err == nil && strings.TrimSpace(existingEpID) != "" {
		epID = existingEpID
	} else {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO llm_endpoints (`+llmEndpointColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			epID, admin.ID, "Imported from environment", model.LLMAPITypeOpenAIChat, epBaseURL,
			keyEnc, keyHint, "", "[]",
			maxConc, 1,
			model.LLMTestStatusOK, "", nowNs,
			nowNs, nowNs,
		); err != nil {
			return LegacyLLMImportResult{}, fmt.Errorf("store: import legacy LLM endpoint: %w", err)
		}
	}

	ensureModelTx := func(wireID string, supportsVision bool) (string, error) {
		var existingID string
		qerr := tx.QueryRowContext(ctx,
			`SELECT id FROM llm_models WHERE endpoint_id = ? AND owner_user_id = ? AND model_id = ? LIMIT 1`,
			epID, admin.ID, wireID,
		).Scan(&existingID)
		if qerr == nil && strings.TrimSpace(existingID) != "" {
			return existingID, nil
		}
		mid := newUUID()
		if _, ierr := tx.ExecContext(ctx,
			`INSERT INTO llm_models (`+llmModelColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			mid, epID, admin.ID, wireID, wireID,
			0, maxTok, 1, boolInt(supportsVision),
			"", 1,
			model.LLMTestStatusOK, "", nowNs,
			nowNs, nowNs,
		); ierr != nil {
			return "", ierr
		}
		return mid, nil
	}

	defModelID, err := ensureModelTx(defWireModel, visWireModel == defWireModel && visWireModel != "")
	if err != nil {
		return LegacyLLMImportResult{}, fmt.Errorf("store: import legacy default LLM model: %w", err)
	}

	modelsByWire := map[string]string{
		defWireModel: defModelID,
	}
	var visModelID string
	if visWireModel != "" {
		if visWireModel == defWireModel {
			visModelID = defModelID
		} else {
			visModelID, err = ensureModelTx(visWireModel, true)
			if err != nil {
				return LegacyLLMImportResult{}, fmt.Errorf("store: import legacy vision LLM model: %w", err)
			}
			modelsByWire[visWireModel] = visModelID
		}
	}

	// isUsableModelTx checks whether modelRowID is an enabled model on an enabled
	// endpoint owned by userID or granted by an active grantor.
	isUsableModelTx := func(userID, modelRowID string) bool {
		modelRowID = strings.TrimSpace(modelRowID)
		if modelRowID == "" {
			return false
		}
		var ok int
		qerr := tx.QueryRowContext(ctx, `
			SELECT COUNT(1)
			FROM llm_models m
			JOIN llm_endpoints e ON e.id = m.endpoint_id
			WHERE m.id = ? AND m.enabled = 1 AND e.enabled = 1
			  AND (
			    m.owner_user_id = ?
			    OR EXISTS (
			      SELECT 1 FROM user_llm_grants g
			      JOIN users gu ON gu.id = g.grantor_user_id
			      WHERE g.grantee_user_id = ? AND g.llm_model_id = m.id
			        AND g.grantor_user_id = m.owner_user_id
			        AND g.grantor_user_id = e.owner_user_id
			        AND gu.disabled = 0
			    )
			  )`,
			modelRowID, userID, userID,
		).Scan(&ok)
		return qerr == nil && ok > 0
	}

	setDefaultsIfUnusableTx := func(userID, chatModelID, visionModelID string) error {
		var existingChat, existingVis string
		qerr := tx.QueryRowContext(ctx, `SELECT default_llm_model_id, default_vision_llm_model_id FROM user_settings WHERE user = ?`, userID).Scan(&existingChat, &existingVis)
		if qerr != nil && !errors.Is(qerr, ErrNotFound) && qerr.Error() != "sql: no rows in result set" {
			return qerr
		}
		newChat := existingChat
		if !isUsableModelTx(userID, existingChat) {
			newChat = chatModelID
		}
		newVis := existingVis
		if visionModelID != "" && !isUsableModelTx(userID, existingVis) {
			newVis = visionModelID
		}
		if newChat == existingChat && newVis == existingVis {
			return nil
		}
		_, uerr := tx.ExecContext(ctx,
			`INSERT INTO user_settings (user, default_llm_model_id, default_vision_llm_model_id, updated_at)
			 VALUES (?, ?, ?, ?)
			 ON CONFLICT(user) DO UPDATE SET
			   default_llm_model_id = excluded.default_llm_model_id,
			   default_vision_llm_model_id = excluded.default_vision_llm_model_id,
			   updated_at = excluded.updated_at`,
			userID, newChat, newVis, nowNs,
		)
		return uerr
	}

	if err := setDefaultsIfUnusableTx(admin.ID, defModelID, visModelID); err != nil {
		return LegacyLLMImportResult{}, err
	}

	// Grant imported model(s) to every other existing user and set their default
	// (and default vision model) only if they lack a usable one so users with
	// their own Stage-1 default keep it while everyone else stays working.
	grantedUsers := 0
	for _, u := range users {
		if u.ID == admin.ID {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO user_llm_grants (id, grantee_user_id, grantor_user_id, llm_model_id, created_at) VALUES (?,?,?,?,?)`,
			newUUID(), u.ID, admin.ID, defModelID, nowNs,
		); err != nil {
			return LegacyLLMImportResult{}, fmt.Errorf("store: grant imported default model to %s: %w", u.ID, err)
		}
		if visModelID != "" && visModelID != defModelID {
			if _, err := tx.ExecContext(ctx,
				`INSERT OR IGNORE INTO user_llm_grants (id, grantee_user_id, grantor_user_id, llm_model_id, created_at) VALUES (?,?,?,?,?)`,
				newUUID(), u.ID, admin.ID, visModelID, nowNs,
			); err != nil {
				return LegacyLLMImportResult{}, fmt.Errorf("store: grant imported vision model to %s: %w", u.ID, err)
			}
		}
		if err := setDefaultsIfUnusableTx(u.ID, defModelID, visModelID); err != nil {
			return LegacyLLMImportResult{}, err
		}
		grantedUsers++
	}

	// Map matching bots.model / bots.vision_model atomically inside the same tx.
	type pendingNotice struct {
		pod        model.Pod
		bot        model.Bot
		legacyChat string
		legacyVis  string
	}
	mappedBots := 0
	var pendingNotices []pendingNotice
	for _, b := range bots {
		updated := false
		var unmatchedChat, unmatchedVis string
		if strings.TrimSpace(b.LLMModelID) == "" {
			legacyChat := strings.TrimSpace(b.Model)
			if legacyChat != "" && legacyChat != defWireModel {
				if mid, ok := modelsByWire[legacyChat]; ok {
					b.LLMModelID = mid
					updated = true
					mappedBots++
				} else {
					unmatchedChat = legacyChat
				}
			}
		}
		if strings.TrimSpace(b.VisionLLMModelID) == "" {
			legacyVis := strings.TrimSpace(b.VisionModel)
			if legacyVis != "" {
				if mid, ok := modelsByWire[legacyVis]; ok {
					b.VisionLLMModelID = mid
					updated = true
					mappedBots++
				} else {
					unmatchedVis = legacyVis
				}
			}
		}
		if updated {
			if _, err := tx.ExecContext(ctx,
				`UPDATE bots SET llm_model_id = ?, vision_llm_model_id = ? WHERE id = ?`,
				b.LLMModelID, b.VisionLLMModelID, b.ID,
			); err != nil {
				return LegacyLLMImportResult{}, fmt.Errorf("store: map legacy bot %s: %w", b.ID, err)
			}
		}
		if unmatchedChat != "" || unmatchedVis != "" {
			pendingNotices = append(pendingNotices, pendingNotice{
				pod:        podByID[b.PodID],
				bot:        b,
				legacyChat: unmatchedChat,
				legacyVis:  unmatchedVis,
			})
		}
	}

	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO store_migrations (name, applied_at) VALUES (?, ?)`, MigrationLLMEnvBootstrapImport, nowNs); err != nil {
		return LegacyLLMImportResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return LegacyLLMImportResult{}, err
	}

	var unmatched []LegacyUnmatchedBot
	for _, pn := range pendingNotices {
		noticeWritten := s.appendLegacyModelNote(ctx, pn.pod, pn.bot, pn.legacyChat, pn.legacyVis)
		unmatched = append(unmatched, LegacyUnmatchedBot{
			PodID:         pn.bot.PodID,
			PodSlug:       pn.pod.Slug,
			BotID:         pn.bot.ID,
			BotName:       pn.bot.Name,
			LegacyModel:   pn.legacyChat,
			LegacyVision:  pn.legacyVis,
			NoticeWritten: noticeWritten,
		})
	}

	return LegacyLLMImportResult{
		Skipped:        false,
		AdminUserID:    admin.ID,
		EndpointID:     epID,
		DefaultModelID: defModelID,
		VisionModelID:  visModelID,
		GrantedUsers:   grantedUsers,
		MappedBots:     mappedBots,
		UnmatchedBots:  unmatched,
	}, nil
}

func (s *SQLiteStore) mapLegacyBotModels(ctx context.Context, modelsByWire map[string]model.LLMModel, defWireModel string) (int, []LegacyUnmatchedBot, error) {
	bots, err := s.ListAllBots(ctx)
	if err != nil {
		return 0, nil, err
	}
	pods, err := s.ListPods(ctx)
	if err != nil {
		return 0, nil, err
	}
	podByID := make(map[string]model.Pod, len(pods))
	for _, p := range pods {
		podByID[p.ID] = p
	}

	mapped := 0
	var unmatched []LegacyUnmatchedBot
	for _, b := range bots {
		updated := false
		var unmatchedChat, unmatchedVis string

		if strings.TrimSpace(b.LLMModelID) == "" {
			legacyChat := strings.TrimSpace(b.Model)
			if legacyChat != "" && legacyChat != defWireModel {
				if m, ok := modelsByWire[legacyChat]; ok {
					b.LLMModelID = m.ID
					updated = true
					mapped++
				} else {
					unmatchedChat = legacyChat
				}
			}
		}
		if strings.TrimSpace(b.VisionLLMModelID) == "" {
			legacyVis := strings.TrimSpace(b.VisionModel)
			if legacyVis != "" {
				if m, ok := modelsByWire[legacyVis]; ok {
					b.VisionLLMModelID = m.ID
					updated = true
					mapped++
				} else {
					unmatchedVis = legacyVis
				}
			}
		}

		if updated {
			if _, err := s.UpdateBot(ctx, b); err != nil {
				return mapped, unmatched, err
			}
		}
		if unmatchedChat != "" || unmatchedVis != "" {
			pod := podByID[b.PodID]
			noticeWritten := s.appendLegacyModelNote(ctx, pod, b, unmatchedChat, unmatchedVis)
			unmatched = append(unmatched, LegacyUnmatchedBot{
				PodID:         b.PodID,
				PodSlug:       pod.Slug,
				BotID:         b.ID,
				BotName:       b.Name,
				LegacyModel:   unmatchedChat,
				LegacyVision:  unmatchedVis,
				NoticeWritten: noticeWritten,
			})
		}
	}
	return mapped, unmatched, nil
}

func (s *SQLiteStore) noteAllLegacyBotModels(ctx context.Context, modelsByWire map[string]model.LLMModel, defWireModel string) ([]LegacyUnmatchedBot, error) {
	_, unmatched, err := s.mapLegacyBotModels(ctx, modelsByWire, defWireModel)
	return unmatched, err
}

func (s *SQLiteStore) appendLegacyModelNote(ctx context.Context, pod model.Pod, b model.Bot, legacyChat, legacyVis string) bool {
	var parts []string
	if legacyChat != "" {
		parts = append(parts, fmt.Sprintf("legacy model %q", legacyChat))
	}
	if legacyVis != "" {
		parts = append(parts, fmt.Sprintf("legacy vision model %q", legacyVis))
	}
	if len(parts) == 0 {
		return false
	}
	content := fmt.Sprintf(
		"**Legacy LLM model migration notice** — This bot previously configured %s, which did not match any imported endpoint model. It now follows your **Account Default** model rather than routing silently to another model. Pick a specific model in Bot Settings → Model if you want a different one.",
		strings.Join(parts, " and "),
	)
	_, err := s.AppendMessage(ctx, model.Message{
		BotID:     b.ID,
		PodID:     b.PodID,
		Role:      "system",
		EventType: model.EventErrorNotice,
		Content:   content,
	})
	return err == nil
}
