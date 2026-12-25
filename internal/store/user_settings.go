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

// EditUserSettings writes the account settings that edit names, as model.Store says.
func (s *SQLiteStore) EditUserSettings(ctx context.Context, user string, edit func(current model.UserSettings) (model.UserSettingsChange, error)) (before, after model.UserSettings, err error) {
	if user == "" {
		return before, after, fmt.Errorf("store: user must not be empty")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return before, after, err
	}
	defer tx.Rollback()
	read := func(us *model.UserSettings) error {
		us.User = user
		err := scanUserSettings(tx.QueryRowContext(ctx, `SELECT `+userSettingsColumns+` FROM user_settings WHERE user = ?`, user), us)
		if err == sql.ErrNoRows {
			return nil
		}
		return err
	}
	if err := read(&before); err != nil {
		return before, after, err
	}
	c, err := edit(before)
	if err != nil {
		return before, after, err
	}

	var columns columnSet
	setIf(&columns, "image_base_url", c.ImageBaseURL)
	setIf(&columns, "image_api_key", c.ImageAPIKey)
	setIf(&columns, "image_model", c.ImageModel)
	setIf(&columns, "tts_pronunciations_json", c.TTSPronunciationsJSON)
	setIf(&columns, "push_prefs_json", c.PushPrefsJSON)
	if len(columns.names) == 0 {
		return before, before, tx.Commit()
	}
	columns.set("updated_at", toNanos(nowUTC()))
	if _, err := tx.ExecContext(ctx, `INSERT INTO user_settings (user) VALUES (?) ON CONFLICT(user) DO NOTHING`, user); err != nil {
		return before, after, err
	}
	if err := columns.update(ctx, tx, "user_settings", "user", user); err != nil {
		return before, after, err
	}
	if err := read(&after); err != nil {
		return before, after, err
	}
	return before, after, tx.Commit()
}

// UpsertUserSettings writes all settings that EditUserSettings can. For tests.
func (s *SQLiteStore) UpsertUserSettings(ctx context.Context, us model.UserSettings) error {
	_, _, err := s.EditUserSettings(ctx, us.User, func(model.UserSettings) (model.UserSettingsChange, error) {
		return model.UserSettingsChange{ImageBaseURL: &us.ImageBaseURL, ImageAPIKey: &us.ImageAPIKey, ImageModel: &us.ImageModel,
			TTSPronunciationsJSON: &us.TTSPronunciationsJSON, PushPrefsJSON: &us.PushPrefsJSON}, nil
	})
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
