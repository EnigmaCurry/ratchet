package store

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

const userSettingsColumns = `user, image_base_url, image_api_key, image_model, tts_pronunciations_json, push_prefs_json, default_llm_model_id, default_vision_llm_model_id, updated_at`

func scanUserSettings(sc rowScanner, us *model.UserSettings) error {
	var updatedAt int64
	if err := sc.Scan(&us.User, &us.ImageBaseURL, &us.ImageAPIKey, &us.ImageModel, &us.TTSPronunciationsJSON, &us.PushPrefsJSON, &us.DefaultLLMModelID, &us.DefaultVisionLLMModelID, &updatedAt); err != nil {
		return err
	}
	us.UpdatedAt = fromNanos(updatedAt)
	return nil
}

// GetUserSettings returns a user's image-generation settings, or (nil, nil)
// when no row exists for the user.
func (s *SQLiteStore) GetUserSettings(ctx context.Context, user string) (*model.UserSettings, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+userSettingsColumns+` FROM user_settings WHERE user = ?`, user)
	var us model.UserSettings
	if err := scanUserSettings(row, &us); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &us, nil
}

// UpsertUserSettings inserts or updates a user's general account settings
// (image generation, TTS pronunciations, and push notification preferences).
// It intentionally never writes default_llm_model_id or
// default_vision_llm_model_id — those columns are owned exclusively by
// SetUserDefaultLLMModel and SetUserDefaultVisionLLMModel so saving general
// preferences can never wipe LLM defaults.
func (s *SQLiteStore) UpsertUserSettings(ctx context.Context, settings model.UserSettings) error {
	if settings.User == "" {
		return fmt.Errorf("store: user must not be empty")
	}
	if settings.UpdatedAt.IsZero() {
		settings.UpdatedAt = nowUTC()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO user_settings (user, image_base_url, image_api_key, image_model, tts_pronunciations_json, push_prefs_json, updated_at)
		 VALUES (?,?,?,?,?,?,?)
		 ON CONFLICT(user) DO UPDATE SET
		   image_base_url = excluded.image_base_url,
		   image_api_key = excluded.image_api_key,
		   image_model   = excluded.image_model,
		   tts_pronunciations_json = excluded.tts_pronunciations_json,
		   push_prefs_json = excluded.push_prefs_json,
		   updated_at    = excluded.updated_at`,
		settings.User, settings.ImageBaseURL, settings.ImageAPIKey, settings.ImageModel, settings.TTSPronunciationsJSON, settings.PushPrefsJSON, toNanos(settings.UpdatedAt),
	)
	return err
}

// SetUserDefaultLLMModel updates only user_settings.default_llm_model_id
// without clobbering image/TTS/push/vision preferences on the same row.
func (s *SQLiteStore) SetUserDefaultLLMModel(ctx context.Context, user, modelRowID string) error {
	if user == "" {
		return fmt.Errorf("store: user must not be empty")
	}
	now := toNanos(nowUTC())
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO user_settings (user, default_llm_model_id, updated_at)
		 VALUES (?, ?, ?)
		 ON CONFLICT(user) DO UPDATE SET
		   default_llm_model_id = excluded.default_llm_model_id,
		   updated_at = excluded.updated_at`,
		user, modelRowID, now,
	)
	return err
}

// SetUserDefaultVisionLLMModel updates only user_settings.default_vision_llm_model_id
// without clobbering chat default or image/TTS/push preferences on the same row.
func (s *SQLiteStore) SetUserDefaultVisionLLMModel(ctx context.Context, user, modelRowID string) error {
	if user == "" {
		return fmt.Errorf("store: user must not be empty")
	}
	now := toNanos(nowUTC())
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO user_settings (user, default_vision_llm_model_id, updated_at)
		 VALUES (?, ?, ?)
		 ON CONFLICT(user) DO UPDATE SET
		   default_vision_llm_model_id = excluded.default_vision_llm_model_id,
		   updated_at = excluded.updated_at`,
		user, modelRowID, now,
	)
	return err
}

// ResolveImageGenSettings resolves the account-level image-generation settings
// used by webhook/schedule/bot turns in any Pod: it prefers preferredUser's row
// when it actually configures a key or endpoint, else falls back to the most
// recently updated row that does, else returns (nil, nil).
func (s *SQLiteStore) ResolveImageGenSettings(ctx context.Context, preferredUser string) (*model.UserSettings, error) {
	if preferredUser != "" {
		us, err := s.GetUserSettings(ctx, preferredUser)
		if err != nil {
			return nil, err
		}
		if us != nil && (us.ImageAPIKey != "" || us.ImageBaseURL != "") {
			return us, nil
		}
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT `+userSettingsColumns+` FROM user_settings
		 WHERE image_api_key != '' OR image_base_url != ''
		 ORDER BY updated_at DESC LIMIT 1`)
	var us model.UserSettings
	if err := scanUserSettings(row, &us); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &us, nil
}
