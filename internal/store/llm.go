package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// ErrLLMLimitReached is returned by CreateLLMEndpointWithLimit and
// CreateLLMModelWithLimit when an account or endpoint has reached its cap.
var ErrLLMLimitReached = errors.New("store: LLM resource limit reached")

const llmEndpointColumns = `id, owner_user_id, name, api_type, base_url, api_key_enc, api_key_hint, headers_enc, header_names_json, max_concurrent, enabled, last_test_status, last_test_error, last_test_at, created_at, updated_at`

const llmModelColumns = `id, endpoint_id, owner_user_id, model_id, display_name, context_window, max_tokens, supports_tools, supports_vision, default_reasoning_effort, enabled, last_test_status, last_test_json, last_test_at, created_at, updated_at`

func scanLLMEndpoint(sc rowScanner, ep *model.LLMEndpoint) error {
	var headerNamesJSON string
	var enabledInt int
	var lastTestAt, createdAt, updatedAt int64
	if err := sc.Scan(
		&ep.ID, &ep.OwnerUserID, &ep.Name, &ep.APIType, &ep.BaseURL,
		&ep.APIKeyEnc, &ep.APIKeyHint, &ep.HeadersEnc, &headerNamesJSON,
		&ep.MaxConcurrent, &enabledInt,
		&ep.LastTestStatus, &ep.LastTestError, &lastTestAt,
		&createdAt, &updatedAt,
	); err != nil {
		return err
	}
	ep.HasAPIKey = ep.APIKeyEnc != ""
	ep.HeaderNames = unmarshalStringSlice(headerNamesJSON)
	if ep.HeaderNames == nil {
		ep.HeaderNames = []string{}
	}
	ep.Enabled = enabledInt != 0
	if lastTestAt != 0 {
		ep.LastTestAt = fromNanos(lastTestAt)
	}
	ep.CreatedAt = fromNanos(createdAt)
	ep.UpdatedAt = fromNanos(updatedAt)
	return nil
}

func scanLLMModel(sc rowScanner, m *model.LLMModel) error {
	var supportsTools, supportsVision, enabledInt int
	var lastTestAt, createdAt, updatedAt int64
	if err := sc.Scan(
		&m.ID, &m.EndpointID, &m.OwnerUserID, &m.ModelID, &m.DisplayName,
		&m.ContextWindow, &m.MaxTokens, &supportsTools, &supportsVision,
		&m.DefaultReasoningEffort, &enabledInt,
		&m.LastTestStatus, &m.LastTestJSON, &lastTestAt,
		&createdAt, &updatedAt,
	); err != nil {
		return err
	}
	m.SupportsTools = supportsTools != 0
	m.SupportsVision = supportsVision != 0
	m.Enabled = enabledInt != 0
	if lastTestAt != 0 {
		m.LastTestAt = fromNanos(lastTestAt)
	}
	m.CreatedAt = fromNanos(createdAt)
	m.UpdatedAt = fromNanos(updatedAt)
	return nil
}

// CreateLLMEndpoint inserts a new user-owned LLM endpoint without enforcing a count cap.
func (s *SQLiteStore) CreateLLMEndpoint(ctx context.Context, ep model.LLMEndpoint) (model.LLMEndpoint, error) {
	return s.CreateLLMEndpointWithLimit(ctx, ep, 0)
}

// CreateLLMEndpointWithLimit atomically checks the per-user endpoint cap (when
// maxPerUser > 0) and inserts the endpoint inside a single SQLite transaction.
func (s *SQLiteStore) CreateLLMEndpointWithLimit(ctx context.Context, ep model.LLMEndpoint, maxPerUser int) (model.LLMEndpoint, error) {
	ep.OwnerUserID = strings.TrimSpace(ep.OwnerUserID)
	ep.Name = strings.TrimSpace(ep.Name)
	ep.BaseURL = strings.TrimRight(strings.TrimSpace(ep.BaseURL), "/")
	if ep.OwnerUserID == "" {
		return model.LLMEndpoint{}, fmt.Errorf("store: endpoint owner_user_id must not be empty")
	}
	if ep.Name == "" {
		return model.LLMEndpoint{}, fmt.Errorf("store: endpoint name must not be empty")
	}
	if ep.BaseURL == "" {
		return model.LLMEndpoint{}, fmt.Errorf("store: endpoint base_url must not be empty")
	}
	if strings.TrimSpace(ep.APIType) == "" {
		ep.APIType = model.LLMAPITypeOpenAIChat
	}
	if ep.ID == "" {
		ep.ID = newUUID()
	}
	now := nowUTC()
	if ep.CreatedAt.IsZero() {
		ep.CreatedAt = now
	}
	if ep.UpdatedAt.IsZero() {
		ep.UpdatedAt = ep.CreatedAt
	}
	if ep.HeaderNames == nil {
		ep.HeaderNames = []string{}
	}
	var lastTestAt int64
	if !ep.LastTestAt.IsZero() {
		lastTestAt = toNanos(ep.LastTestAt)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.LLMEndpoint{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if maxPerUser > 0 {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM llm_endpoints WHERE owner_user_id = ?`, ep.OwnerUserID).Scan(&count); err != nil {
			return model.LLMEndpoint{}, err
		}
		if count >= maxPerUser {
			return model.LLMEndpoint{}, fmt.Errorf("%w: endpoint limit reached (maximum %d endpoints per account)", ErrLLMLimitReached, maxPerUser)
		}
	}

	_, err = tx.ExecContext(ctx,
		`INSERT INTO llm_endpoints (`+llmEndpointColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		ep.ID, ep.OwnerUserID, ep.Name, ep.APIType, ep.BaseURL,
		ep.APIKeyEnc, ep.APIKeyHint, ep.HeadersEnc, marshalStringSlice(ep.HeaderNames),
		ep.MaxConcurrent, boolInt(ep.Enabled),
		ep.LastTestStatus, ep.LastTestError, lastTestAt,
		toNanos(ep.CreatedAt), toNanos(ep.UpdatedAt),
	)
	if err != nil {
		return model.LLMEndpoint{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.LLMEndpoint{}, err
	}
	ep.HasAPIKey = ep.APIKeyEnc != ""
	return ep, nil
}

// GetLLMEndpoint looks up an endpoint by ID.
func (s *SQLiteStore) GetLLMEndpoint(ctx context.Context, id string) (model.LLMEndpoint, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+llmEndpointColumns+` FROM llm_endpoints WHERE id = ?`, strings.TrimSpace(id))
	var ep model.LLMEndpoint
	if err := scanLLMEndpoint(row, &ep); err != nil {
		if err == sql.ErrNoRows {
			return model.LLMEndpoint{}, ErrNotFound
		}
		return model.LLMEndpoint{}, err
	}
	return ep, nil
}

// GetLLMEndpointForOwner looks up an endpoint strictly scoped to ownerUserID.
func (s *SQLiteStore) GetLLMEndpointForOwner(ctx context.Context, ownerUserID, id string) (model.LLMEndpoint, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+llmEndpointColumns+` FROM llm_endpoints WHERE id = ? AND owner_user_id = ?`,
		strings.TrimSpace(id), strings.TrimSpace(ownerUserID),
	)
	var ep model.LLMEndpoint
	if err := scanLLMEndpoint(row, &ep); err != nil {
		if err == sql.ErrNoRows {
			return model.LLMEndpoint{}, ErrNotFound
		}
		return model.LLMEndpoint{}, err
	}
	return ep, nil
}

// ListLLMEndpointsByOwner returns all LLM endpoints owned by ownerUserID.
func (s *SQLiteStore) ListLLMEndpointsByOwner(ctx context.Context, ownerUserID string) ([]model.LLMEndpoint, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+llmEndpointColumns+` FROM llm_endpoints WHERE owner_user_id = ? ORDER BY created_at ASC, name ASC`,
		strings.TrimSpace(ownerUserID),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.LLMEndpoint{}
	for rows.Next() {
		var ep model.LLMEndpoint
		if err := scanLLMEndpoint(rows, &ep); err != nil {
			return nil, err
		}
		out = append(out, ep)
	}
	return out, rows.Err()
}

// EditLLMEndpoint writes the settings of an endpoint that edit names, as model.Store says.
func (s *SQLiteStore) EditLLMEndpoint(ctx context.Context, ownerUserID, id string, edit func(current model.LLMEndpoint) (model.LLMEndpointChange, error)) (before, after model.LLMEndpoint, err error) {
	ownerUserID, id = strings.TrimSpace(ownerUserID), strings.TrimSpace(id)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return before, after, err
	}
	defer tx.Rollback()
	read := func(ep *model.LLMEndpoint) error {
		err := scanLLMEndpoint(tx.QueryRowContext(ctx, `SELECT `+llmEndpointColumns+` FROM llm_endpoints WHERE id = ? AND owner_user_id = ?`, id, ownerUserID), ep)
		if err == sql.ErrNoRows {
			return ErrNotFound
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
	if c.Name != nil {
		name := strings.TrimSpace(*c.Name)
		if name == "" {
			return before, after, fmt.Errorf("store: endpoint name must not be empty")
		}
		columns.set("name", name)
	}
	if c.APIType != nil {
		columns.set("api_type", cmp.Or(strings.TrimSpace(*c.APIType), model.LLMAPITypeOpenAIChat))
	}
	if c.BaseURL != nil {
		baseURL := strings.TrimRight(strings.TrimSpace(*c.BaseURL), "/")
		if baseURL == "" {
			return before, after, fmt.Errorf("store: endpoint base_url must not be empty")
		}
		columns.set("base_url", baseURL)
	}
	if c.APIKey != nil {
		columns.set("api_key_enc", c.APIKey.Enc)
		columns.set("api_key_hint", c.APIKey.Hint)
	}
	if c.Headers != nil {
		columns.set("headers_enc", c.Headers.Enc)
		columns.set("header_names_json", marshalStringSlice(c.Headers.Names))
	}
	setIf(&columns, "max_concurrent", c.MaxConcurrent)
	setBoolIf(&columns, "enabled", c.Enabled)
	if len(columns.names) == 0 {
		return before, before, tx.Commit()
	}
	columns.set("updated_at", toNanos(nowUTC()))
	if err := columns.update(ctx, tx, "llm_endpoints", "id", id); err != nil {
		return before, after, err
	}
	if err := read(&after); err != nil {
		return before, after, err
	}
	return before, after, tx.Commit()
}

// UpdateLLMEndpoint writes all settings of an endpoint. For tests; see EditLLMEndpoint.
func (s *SQLiteStore) UpdateLLMEndpoint(ctx context.Context, ep model.LLMEndpoint) (model.LLMEndpoint, error) {
	_, ep, err := s.EditLLMEndpoint(ctx, ep.OwnerUserID, ep.ID, func(model.LLMEndpoint) (model.LLMEndpointChange, error) {
		return model.LLMEndpointChange{Name: &ep.Name, APIType: &ep.APIType, BaseURL: &ep.BaseURL, APIKey: &model.SealedAPIKey{Enc: ep.APIKeyEnc, Hint: ep.APIKeyHint},
			Headers: &model.SealedHeaders{Enc: ep.HeadersEnc, Names: ep.HeaderNames}, MaxConcurrent: &ep.MaxConcurrent, Enabled: &ep.Enabled}, nil
	})
	return ep, err
}

// UpdateLLMEndpointTestResult records the outcome of the latest endpoint test.
func (s *SQLiteStore) UpdateLLMEndpointTestResult(ctx context.Context, id, status, errMsg string, at time.Time) error {
	if at.IsZero() {
		at = nowUTC()
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE llm_endpoints SET last_test_status=?, last_test_error=?, last_test_at=?, updated_at=? WHERE id=?`,
		status, errMsg, toNanos(at), toNanos(nowUTC()), strings.TrimSpace(id),
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteLLMEndpoint deletes an endpoint (cascading its child models) scoped to
// ownerUserID. Any user_settings.default_llm_model_id pointing at a model on
// this endpoint is cleared. When resetBots is true, ownerUserID's bots
// referencing those models are reset to "" (Account Default); otherwise they
// retain the deleted ID so turns fail closed.
func (s *SQLiteStore) DeleteLLMEndpoint(ctx context.Context, ownerUserID, id string, resetBots bool) error {
	ownerUserID = strings.TrimSpace(ownerUserID)
	id = strings.TrimSpace(id)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	var exists string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM llm_endpoints WHERE id = ? AND owner_user_id = ?`, id, ownerUserID).Scan(&exists); err != nil {
		tx.Rollback()
		if err == sql.ErrNoRows {
			return ErrNotFound
		}
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE user_settings SET default_llm_model_id = '' WHERE default_llm_model_id IN (SELECT id FROM llm_models WHERE endpoint_id = ?)`,
		id,
	); err != nil {
		tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE user_settings SET default_vision_llm_model_id = '' WHERE default_vision_llm_model_id IN (SELECT id FROM llm_models WHERE endpoint_id = ?)`,
		id,
	); err != nil {
		tx.Rollback()
		return err
	}
	if resetBots {
		const podOwnerClause = `(owner_user_id = ? OR (owner_user_id = '' AND created_by = ?) OR (owner_user_id = '' AND created_by = '' AND EXISTS (SELECT 1 FROM users u WHERE u.id = ? AND u.role = 'admin' AND u.disabled = 0)))`
		// Scope resets to real bots (kind='bot'): task rows keep their stored
		// llm_model_id so they fall back directly to their parent's model with
		// a notice rather than silently switching to a third model.
		if _, err := tx.ExecContext(ctx,
			`UPDATE bots SET llm_model_id = '' WHERE kind = ? AND llm_model_id IN (SELECT id FROM llm_models WHERE endpoint_id = ?) AND pod_id IN (SELECT id FROM pods WHERE `+podOwnerClause+`)`,
			model.BotKindBot, id, ownerUserID, ownerUserID, ownerUserID,
		); err != nil {
			tx.Rollback()
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE bots SET vision_llm_model_id = '' WHERE kind = ? AND vision_llm_model_id IN (SELECT id FROM llm_models WHERE endpoint_id = ?) AND pod_id IN (SELECT id FROM pods WHERE `+podOwnerClause+`)`,
			model.BotKindBot, id, ownerUserID, ownerUserID, ownerUserID,
		); err != nil {
			tx.Rollback()
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE bots SET task_llm_model_id = '' WHERE kind = ? AND task_llm_model_id IN (SELECT id FROM llm_models WHERE endpoint_id = ?) AND pod_id IN (SELECT id FROM pods WHERE `+podOwnerClause+`)`,
			model.BotKindBot, id, ownerUserID, ownerUserID, ownerUserID,
		); err != nil {
			tx.Rollback()
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM llm_endpoints WHERE id = ? AND owner_user_id = ?`, id, ownerUserID); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// CreateLLMModel inserts a named model under an endpoint owned by m.OwnerUserID.
func (s *SQLiteStore) CreateLLMModel(ctx context.Context, m model.LLMModel) (model.LLMModel, error) {
	return s.CreateLLMModelWithLimit(ctx, m, 0)
}

// CreateLLMModelWithLimit atomically verifies endpoint ownership, enforces
// maxPerEndpoint (when > 0), and inserts the model in one SQLite transaction.
func (s *SQLiteStore) CreateLLMModelWithLimit(ctx context.Context, m model.LLMModel, maxPerEndpoint int) (model.LLMModel, error) {
	m.EndpointID = strings.TrimSpace(m.EndpointID)
	m.OwnerUserID = strings.TrimSpace(m.OwnerUserID)
	m.ModelID = strings.TrimSpace(m.ModelID)
	m.DisplayName = strings.TrimSpace(m.DisplayName)
	if m.EndpointID == "" || m.OwnerUserID == "" {
		return model.LLMModel{}, fmt.Errorf("store: endpoint_id and owner_user_id must not be empty")
	}
	if m.ModelID == "" {
		return model.LLMModel{}, fmt.Errorf("store: model_id must not be empty")
	}
	if m.DisplayName == "" {
		m.DisplayName = m.ModelID
	}
	if m.ID == "" {
		m.ID = newUUID()
	}
	now := nowUTC()
	if m.CreatedAt.IsZero() {
		m.CreatedAt = now
	}
	if m.UpdatedAt.IsZero() {
		m.UpdatedAt = m.CreatedAt
	}
	var lastTestAt int64
	if !m.LastTestAt.IsZero() {
		lastTestAt = toNanos(m.LastTestAt)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.LLMModel{}, err
	}
	defer func() { _ = tx.Rollback() }()

	// Verify the parent endpoint exists and belongs to OwnerUserID.
	var epID string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM llm_endpoints WHERE id = ? AND owner_user_id = ?`, m.EndpointID, m.OwnerUserID).Scan(&epID); err != nil {
		if err == sql.ErrNoRows {
			return model.LLMModel{}, ErrNotFound
		}
		return model.LLMModel{}, err
	}

	if maxPerEndpoint > 0 {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM llm_models WHERE endpoint_id = ?`, m.EndpointID).Scan(&count); err != nil {
			return model.LLMModel{}, err
		}
		if count >= maxPerEndpoint {
			return model.LLMModel{}, fmt.Errorf("%w: model limit reached (maximum %d models per endpoint)", ErrLLMLimitReached, maxPerEndpoint)
		}
	}

	_, err = tx.ExecContext(ctx,
		`INSERT INTO llm_models (`+llmModelColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		m.ID, m.EndpointID, m.OwnerUserID, m.ModelID, m.DisplayName,
		m.ContextWindow, m.MaxTokens, boolInt(m.SupportsTools), boolInt(m.SupportsVision),
		strings.TrimSpace(m.DefaultReasoningEffort), boolInt(m.Enabled),
		m.LastTestStatus, m.LastTestJSON, lastTestAt,
		toNanos(m.CreatedAt), toNanos(m.UpdatedAt),
	)
	if err != nil {
		if isUniqueViolation(err) {
			return model.LLMModel{}, fmt.Errorf("store: model %q already exists on this endpoint", m.ModelID)
		}
		return model.LLMModel{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.LLMModel{}, err
	}
	return m, nil
}

// GetLLMModel looks up a model row by ID.
func (s *SQLiteStore) GetLLMModel(ctx context.Context, id string) (model.LLMModel, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+llmModelColumns+` FROM llm_models WHERE id = ?`, strings.TrimSpace(id))
	var m model.LLMModel
	if err := scanLLMModel(row, &m); err != nil {
		if err == sql.ErrNoRows {
			return model.LLMModel{}, ErrNotFound
		}
		return model.LLMModel{}, err
	}
	return m, nil
}

// GetLLMModelForOwner looks up a model strictly scoped to ownerUserID.
func (s *SQLiteStore) GetLLMModelForOwner(ctx context.Context, ownerUserID, id string) (model.LLMModel, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+llmModelColumns+` FROM llm_models WHERE id = ? AND owner_user_id = ?`,
		strings.TrimSpace(id), strings.TrimSpace(ownerUserID),
	)
	var m model.LLMModel
	if err := scanLLMModel(row, &m); err != nil {
		if err == sql.ErrNoRows {
			return model.LLMModel{}, ErrNotFound
		}
		return model.LLMModel{}, err
	}
	return m, nil
}

// ListLLMModelsByOwner returns all models owned by ownerUserID.
func (s *SQLiteStore) ListLLMModelsByOwner(ctx context.Context, ownerUserID string) ([]model.LLMModel, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+llmModelColumns+` FROM llm_models WHERE owner_user_id = ? ORDER BY created_at ASC, display_name ASC, model_id ASC`,
		strings.TrimSpace(ownerUserID),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.LLMModel{}
	for rows.Next() {
		var m model.LLMModel
		if err := scanLLMModel(rows, &m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ListLLMModelsByEndpoint returns all models under endpointID.
func (s *SQLiteStore) ListLLMModelsByEndpoint(ctx context.Context, endpointID string) ([]model.LLMModel, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+llmModelColumns+` FROM llm_models WHERE endpoint_id = ? ORDER BY created_at ASC, display_name ASC, model_id ASC`,
		strings.TrimSpace(endpointID),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.LLMModel{}
	for rows.Next() {
		var m model.LLMModel
		if err := scanLLMModel(rows, &m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// EditLLMModel writes the settings of a model that edit names, as model.Store says.
func (s *SQLiteStore) EditLLMModel(ctx context.Context, ownerUserID, id string, edit func(current model.LLMModel) (model.LLMModelChange, error)) (before, after model.LLMModel, err error) {
	ownerUserID, id = strings.TrimSpace(ownerUserID), strings.TrimSpace(id)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return before, after, err
	}
	defer tx.Rollback()
	read := func(m *model.LLMModel) error {
		err := scanLLMModel(tx.QueryRowContext(ctx, `SELECT `+llmModelColumns+` FROM llm_models WHERE id = ? AND owner_user_id = ?`, id, ownerUserID), m)
		if err == sql.ErrNoRows {
			return ErrNotFound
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
	modelID := before.ModelID
	if c.ModelID != nil {
		if modelID = strings.TrimSpace(*c.ModelID); modelID == "" {
			return before, after, fmt.Errorf("store: model_id must not be empty")
		}
		columns.set("model_id", modelID)
	}
	if c.DisplayName != nil {
		columns.set("display_name", cmp.Or(strings.TrimSpace(*c.DisplayName), modelID))
	}
	setIf(&columns, "context_window", c.ContextWindow)
	setIf(&columns, "max_tokens", c.MaxTokens)
	setBoolIf(&columns, "supports_tools", c.SupportsTools)
	setBoolIf(&columns, "supports_vision", c.SupportsVision)
	if c.DefaultReasoningEffort != nil {
		columns.set("default_reasoning_effort", strings.TrimSpace(*c.DefaultReasoningEffort))
	}
	setBoolIf(&columns, "enabled", c.Enabled)
	if len(columns.names) == 0 {
		return before, before, tx.Commit()
	}
	columns.set("updated_at", toNanos(nowUTC()))
	if err := columns.update(ctx, tx, "llm_models", "id", id); err != nil {
		if isUniqueViolation(err) {
			return before, after, fmt.Errorf("store: model %q already exists on this endpoint", modelID)
		}
		return before, after, err
	}
	if err := read(&after); err != nil {
		return before, after, err
	}
	return before, after, tx.Commit()
}

// UpdateLLMModel writes all settings of a model. For tests; see EditLLMModel.
func (s *SQLiteStore) UpdateLLMModel(ctx context.Context, m model.LLMModel) (model.LLMModel, error) {
	_, m, err := s.EditLLMModel(ctx, m.OwnerUserID, m.ID, func(model.LLMModel) (model.LLMModelChange, error) {
		return model.LLMModelChange{ModelID: &m.ModelID, DisplayName: &m.DisplayName, ContextWindow: &m.ContextWindow, MaxTokens: &m.MaxTokens,
			SupportsTools: &m.SupportsTools, SupportsVision: &m.SupportsVision, DefaultReasoningEffort: &m.DefaultReasoningEffort, Enabled: &m.Enabled}, nil
	})
	return m, err
}

// UpdateLLMModelTestResult persists the latest test status/details and, when
// non-nil, updates supports_tools / supports_vision from the probe result.
func (s *SQLiteStore) UpdateLLMModelTestResult(ctx context.Context, id, status, testJSON string, supportsTools, supportsVision *bool, at time.Time) error {
	if at.IsZero() {
		at = nowUTC()
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE llm_models SET last_test_status=?, last_test_json=?, last_test_at=?, supports_tools=COALESCE(?, supports_tools), supports_vision=COALESCE(?, supports_vision), updated_at=? WHERE id=?`,
		status, testJSON, toNanos(at), supportsTools, supportsVision, toNanos(nowUTC()), strings.TrimSpace(id),
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteLLMModel deletes a model row scoped to ownerUserID. Clears
// user_settings.default_llm_model_id if it pointed at id. When resetBots is
// true, resets ownerUserID's bots pointing at id back to "" (Account Default);
// otherwise leaves bots pointing at id so turns fail closed.
func (s *SQLiteStore) DeleteLLMModel(ctx context.Context, ownerUserID, id string, resetBots bool) error {
	ownerUserID = strings.TrimSpace(ownerUserID)
	id = strings.TrimSpace(id)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	var exists string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM llm_models WHERE id = ? AND owner_user_id = ?`, id, ownerUserID).Scan(&exists); err != nil {
		tx.Rollback()
		if err == sql.ErrNoRows {
			return ErrNotFound
		}
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE user_settings SET default_llm_model_id = '' WHERE default_llm_model_id = ?`,
		id,
	); err != nil {
		tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE user_settings SET default_vision_llm_model_id = '' WHERE default_vision_llm_model_id = ?`,
		id,
	); err != nil {
		tx.Rollback()
		return err
	}
	if resetBots {
		const podOwnerClause = `(owner_user_id = ? OR (owner_user_id = '' AND created_by = ?) OR (owner_user_id = '' AND created_by = '' AND EXISTS (SELECT 1 FROM users u WHERE u.id = ? AND u.role = 'admin' AND u.disabled = 0)))`
		// Scope resets to real bots (kind='bot'): task rows keep their stored
		// llm_model_id so they fall back directly to their parent's model with
		// a notice rather than silently switching to a third model.
		if _, err := tx.ExecContext(ctx,
			`UPDATE bots SET llm_model_id = '' WHERE kind = ? AND llm_model_id = ? AND pod_id IN (SELECT id FROM pods WHERE `+podOwnerClause+`)`,
			model.BotKindBot, id, ownerUserID, ownerUserID, ownerUserID,
		); err != nil {
			tx.Rollback()
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE bots SET vision_llm_model_id = '' WHERE kind = ? AND vision_llm_model_id = ? AND pod_id IN (SELECT id FROM pods WHERE `+podOwnerClause+`)`,
			model.BotKindBot, id, ownerUserID, ownerUserID, ownerUserID,
		); err != nil {
			tx.Rollback()
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE bots SET task_llm_model_id = '' WHERE kind = ? AND task_llm_model_id = ? AND pod_id IN (SELECT id FROM pods WHERE `+podOwnerClause+`)`,
			model.BotKindBot, id, ownerUserID, ownerUserID, ownerUserID,
		); err != nil {
			tx.Rollback()
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM llm_models WHERE id = ? AND owner_user_id = ?`, id, ownerUserID); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// GrantLLMModel creates (or returns an existing) user_llm_grants row granting
// granteeUserID access to llmModelID owned by grantorUserID.
func (s *SQLiteStore) GrantLLMModel(ctx context.Context, granteeUserID, grantorUserID, llmModelID string) (model.UserLLMGrant, error) {
	granteeUserID = strings.TrimSpace(granteeUserID)
	grantorUserID = strings.TrimSpace(grantorUserID)
	llmModelID = strings.TrimSpace(llmModelID)
	if granteeUserID == "" || grantorUserID == "" || llmModelID == "" {
		return model.UserLLMGrant{}, fmt.Errorf("store: grantee, grantor, and llm_model_id must not be empty")
	}
	if _, err := s.GetLLMModelForOwner(ctx, grantorUserID, llmModelID); err != nil {
		return model.UserLLMGrant{}, err
	}
	now := nowUTC()
	id := newUUID()
	if _, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO user_llm_grants (id, grantee_user_id, grantor_user_id, llm_model_id, created_at) VALUES (?,?,?,?,?)`,
		id, granteeUserID, grantorUserID, llmModelID, toNanos(now),
	); err != nil {
		return model.UserLLMGrant{}, err
	}
	var g model.UserLLMGrant
	var createdAt int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT id, grantee_user_id, grantor_user_id, llm_model_id, token_limit, budget_period, created_at FROM user_llm_grants WHERE grantee_user_id = ? AND llm_model_id = ?`,
		granteeUserID, llmModelID,
	).Scan(&g.ID, &g.GranteeUserID, &g.GrantorUserID, &g.LLMModelID, &g.TokenLimit, &g.BudgetPeriod, &createdAt); err != nil {
		return model.UserLLMGrant{}, err
	}
	g.CreatedAt = fromNanos(createdAt)
	return g, nil
}

// UpdateLLMGrantBudget sets or clears the per-period token budget on an
// existing grant owned by grantorUserID. When the budget is raised, removed,
// or switched to a different period, current-period notice dedup rows for this
// (grantee, model) pair are cleared so threshold alerts re-evaluate cleanly.
func (s *SQLiteStore) UpdateLLMGrantBudget(ctx context.Context, grantorUserID, llmModelID, granteeUserID string, tokenLimit int64, budgetPeriod string) (model.UserLLMGrant, error) {
	grantorUserID = strings.TrimSpace(grantorUserID)
	llmModelID = strings.TrimSpace(llmModelID)
	granteeUserID = strings.TrimSpace(granteeUserID)
	if grantorUserID == "" || llmModelID == "" || granteeUserID == "" {
		return model.UserLLMGrant{}, ErrNotFound
	}
	normLimit, normPeriod, err := model.ValidateGrantBudget(tokenLimit, budgetPeriod)
	if err != nil {
		return model.UserLLMGrant{}, err
	}
	if _, err := s.GetLLMModelForOwner(ctx, grantorUserID, llmModelID); err != nil {
		return model.UserLLMGrant{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.UserLLMGrant{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var g model.UserLLMGrant
	var createdAt int64
	if err := tx.QueryRowContext(ctx,
		`SELECT id, grantee_user_id, grantor_user_id, llm_model_id, token_limit, budget_period, created_at
		   FROM user_llm_grants
		  WHERE grantor_user_id = ? AND llm_model_id = ? AND grantee_user_id = ?`,
		grantorUserID, llmModelID, granteeUserID,
	).Scan(&g.ID, &g.GranteeUserID, &g.GrantorUserID, &g.LLMModelID, &g.TokenLimit, &g.BudgetPeriod, &createdAt); err != nil {
		if err == sql.ErrNoRows {
			return model.UserLLMGrant{}, ErrNotFound
		}
		return model.UserLLMGrant{}, err
	}

	oldLimit := g.TokenLimit
	oldPeriod := g.BudgetPeriod

	if _, err := tx.ExecContext(ctx,
		`UPDATE user_llm_grants SET token_limit = ?, budget_period = ? WHERE id = ?`,
		normLimit, normPeriod, g.ID,
	); err != nil {
		return model.UserLLMGrant{}, err
	}

	// Clear notice dedup rows when the budget is relaxed (removed or raised)
	// or changes period, so stale alerts clear immediately and fresh alerts can
	// fire if spend later reaches the new threshold.
	relaxed := normLimit == 0 || (oldLimit > 0 && normLimit > oldLimit) || normPeriod != oldPeriod
	if relaxed {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM llm_budget_notices WHERE grantee_user_id = ? AND llm_model_id = ?`,
			granteeUserID, llmModelID,
		); err != nil {
			return model.UserLLMGrant{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return model.UserLLMGrant{}, err
	}
	g.TokenLimit = normLimit
	g.BudgetPeriod = normPeriod
	g.CreatedAt = fromNanos(createdAt)
	return g, nil
}

// GrantLLMModelToAllActiveUsers grants llmModelID (owned by grantorUserID) to
// every active non-disabled user other than grantorUserID. Returns the user IDs
// of newly granted active users (excluding grantor and users who already held
// the grant).
func (s *SQLiteStore) GrantLLMModelToAllActiveUsers(ctx context.Context, grantorUserID, llmModelID string) ([]string, error) {
	grantorUserID = strings.TrimSpace(grantorUserID)
	llmModelID = strings.TrimSpace(llmModelID)
	if grantorUserID == "" || llmModelID == "" {
		return nil, fmt.Errorf("store: grantor and llm_model_id must not be empty")
	}
	if _, err := s.GetLLMModelForOwner(ctx, grantorUserID, llmModelID); err != nil {
		return nil, err
	}
	users, err := s.ListUsers(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	nowNs := toNanos(nowUTC())
	granted := []string{}
	for _, u := range users {
		if u.ID == grantorUserID || u.Disabled {
			continue
		}
		res, ierr := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO user_llm_grants (id, grantee_user_id, grantor_user_id, llm_model_id, created_at) VALUES (?,?,?,?,?)`,
			newUUID(), u.ID, grantorUserID, llmModelID, nowNs,
		)
		if ierr != nil {
			return nil, ierr
		}
		if n, _ := res.RowsAffected(); n > 0 {
			granted = append(granted, u.ID)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return granted, nil
}

// RevokeLLMModelGrant removes granteeUserID's grant on llmModelID (owned by
// grantorUserID) and clears granteeUserID's Account Default / Default Vision
// references if they pointed at llmModelID. Bots explicitly pinning llmModelID
// are left intact so they fail closed with a clear reset notice.
func (s *SQLiteStore) RevokeLLMModelGrant(ctx context.Context, grantorUserID, llmModelID, granteeUserID string) error {
	grantorUserID = strings.TrimSpace(grantorUserID)
	llmModelID = strings.TrimSpace(llmModelID)
	granteeUserID = strings.TrimSpace(granteeUserID)
	if grantorUserID == "" || llmModelID == "" || granteeUserID == "" {
		return ErrNotFound
	}
	if _, err := s.GetLLMModelForOwner(ctx, grantorUserID, llmModelID); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx,
		`DELETE FROM user_llm_grants WHERE grantor_user_id = ? AND llm_model_id = ? AND grantee_user_id = ?`,
		grantorUserID, llmModelID, granteeUserID,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE user_settings SET default_llm_model_id = '' WHERE user = ? AND default_llm_model_id = ?`,
		granteeUserID, llmModelID,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE user_settings SET default_vision_llm_model_id = '' WHERE user = ? AND default_vision_llm_model_id = ?`,
		granteeUserID, llmModelID,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// ApplyInviteLLMGrantIfLive atomically verifies within a single transaction
// that grantorUserID is an active admin owning an enabled llmModelID on an
// enabled endpoint, inserts the user_llm_grants row for granteeUserID, and sets
// granteeUserID's default chat or vision model (purpose = "chat" | "vision").
// Returns (false, nil) without writing anything if the predicate does not hold.
func (s *SQLiteStore) ApplyInviteLLMGrantIfLive(ctx context.Context, granteeUserID, grantorUserID, llmModelID, purpose string) (bool, error) {
	granteeUserID = strings.TrimSpace(granteeUserID)
	grantorUserID = strings.TrimSpace(grantorUserID)
	llmModelID = strings.TrimSpace(llmModelID)
	if granteeUserID == "" || grantorUserID == "" || llmModelID == "" || granteeUserID == grantorUserID {
		return false, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	var liveModelID string
	err = tx.QueryRowContext(ctx,
		`SELECT m.id
		   FROM llm_models m
		   JOIN llm_endpoints e ON e.id = m.endpoint_id
		   JOIN users u ON u.id = m.owner_user_id
		  WHERE m.id = ?
		    AND m.owner_user_id = ?
		    AND m.enabled = 1
		    AND e.owner_user_id = ?
		    AND e.enabled = 1
		    AND u.disabled = 0
		    AND LOWER(TRIM(u.role)) = 'admin'`,
		llmModelID, grantorUserID, grantorUserID,
	).Scan(&liveModelID)
	if err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	nowNs := toNanos(nowUTC())
	if _, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO user_llm_grants (id, grantee_user_id, grantor_user_id, llm_model_id, created_at) VALUES (?,?,?,?,?)`,
		newUUID(), granteeUserID, grantorUserID, liveModelID, nowNs,
	); err != nil {
		return false, err
	}
	switch purpose {
	case "vision":
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO user_settings (user, default_vision_llm_model_id, updated_at)
			 VALUES (?, ?, ?)
			 ON CONFLICT(user) DO UPDATE SET
			   default_vision_llm_model_id = excluded.default_vision_llm_model_id,
			   updated_at = excluded.updated_at`,
			granteeUserID, liveModelID, nowNs,
		); err != nil {
			return false, err
		}
	default:
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO user_settings (user, default_llm_model_id, updated_at)
			 VALUES (?, ?, ?)
			 ON CONFLICT(user) DO UPDATE SET
			   default_llm_model_id = excluded.default_llm_model_id,
			   updated_at = excluded.updated_at`,
			granteeUserID, liveModelID, nowNs,
		); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// RevokeLLMGrantByID removes a grant row by its primary key (scoped to
// grantorUserID) and clears the grantee's Account Default / Default Vision
// settings if they referenced that model. Returns the affected grantee user ID.
func (s *SQLiteStore) RevokeLLMGrantByID(ctx context.Context, grantorUserID, grantID string) (string, error) {
	grantorUserID = strings.TrimSpace(grantorUserID)
	grantID = strings.TrimSpace(grantID)
	if grantorUserID == "" || grantID == "" {
		return "", ErrNotFound
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	var granteeUserID, llmModelID string
	if err := tx.QueryRowContext(ctx,
		`SELECT grantee_user_id, llm_model_id FROM user_llm_grants WHERE id = ? AND grantor_user_id = ?`,
		grantID, grantorUserID,
	).Scan(&granteeUserID, &llmModelID); err != nil {
		if err == sql.ErrNoRows {
			return "", ErrNotFound
		}
		return "", err
	}
	res, err := tx.ExecContext(ctx,
		`DELETE FROM user_llm_grants WHERE id = ? AND grantor_user_id = ?`,
		grantID, grantorUserID,
	)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", ErrNotFound
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE user_settings SET default_llm_model_id = '' WHERE user = ? AND default_llm_model_id = ?`,
		granteeUserID, llmModelID,
	); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE user_settings SET default_vision_llm_model_id = '' WHERE user = ? AND default_vision_llm_model_id = ?`,
		granteeUserID, llmModelID,
	); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return granteeUserID, nil
}

// ListLLMGrantsByGrantor returns all grants (active or dormant) created by
// grantorUserID so any administrator can inspect and revoke grants even after a
// grantor is demoted or disabled.
func (s *SQLiteStore) ListLLMGrantsByGrantor(ctx context.Context, grantorUserID string) ([]model.AdminGrantorGrantInfo, error) {
	grantorUserID = strings.TrimSpace(grantorUserID)
	grantor, err := s.GetUser(ctx, grantorUserID)
	if err != nil {
		return nil, err
	}
	grantorDormant := !grantor.IsAdmin()
	rows, err := s.db.QueryContext(ctx,
		`SELECT g.id, g.llm_model_id, m.display_name, m.model_id,
		        g.grantee_user_id, u.username, u.display_name, u.disabled,
		        m.enabled, e.enabled, g.token_limit, g.budget_period, g.created_at
		   FROM user_llm_grants g
		   JOIN llm_models m ON m.id = g.llm_model_id
		   JOIN llm_endpoints e ON e.id = m.endpoint_id
		   JOIN users u ON u.id = g.grantee_user_id
		  WHERE g.grantor_user_id = ? AND m.owner_user_id = g.grantor_user_id
		  ORDER BY m.display_name ASC, u.username ASC, g.created_at ASC`,
		grantorUserID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.AdminGrantorGrantInfo{}
	for rows.Next() {
		var item model.AdminGrantorGrantInfo
		var disabledInt, mEnabled, eEnabled int
		var createdAt int64
		if err := rows.Scan(
			&item.ID, &item.LLMModelID, &item.ModelDisplayName, &item.WireModelID,
			&item.GranteeUserID, &item.GranteeUsername, &item.GranteeDisplayName, &disabledInt,
			&mEnabled, &eEnabled, &item.TokenLimit, &item.BudgetPeriod, &createdAt,
		); err != nil {
			return nil, err
		}
		if item.ModelDisplayName == "" {
			item.ModelDisplayName = item.WireModelID
		}
		item.GranteeDisabled = disabledInt != 0
		item.Enabled = mEnabled != 0 && eEnabled != 0
		item.Dormant = grantorDormant || !item.Enabled
		item.CreatedAt = fromNanos(createdAt)
		out = append(out, item)
	}
	return out, rows.Err()
}

// ListLLMGrantsForModel returns all grants on llmModelID (owned by grantorUserID)
// along with each grantee's username, status, and count of non-archived bots
// currently pinning or defaulting to that model.
func (s *SQLiteStore) ListLLMGrantsForModel(ctx context.Context, grantorUserID, llmModelID string) ([]model.LLMModelGrantInfo, error) {
	grantorUserID = strings.TrimSpace(grantorUserID)
	llmModelID = strings.TrimSpace(llmModelID)
	if _, err := s.GetLLMModelForOwner(ctx, grantorUserID, llmModelID); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT g.id, g.llm_model_id, g.grantee_user_id, u.username, u.display_name, u.disabled,
		        g.token_limit, g.budget_period, g.created_at,
		        (SELECT COUNT(*)
		           FROM bots b
		           JOIN pods p ON p.id = b.pod_id
		           LEFT JOIN user_settings us ON us.user = g.grantee_user_id
		          WHERE b.kind = 'bot'
		            AND b.archived = 0
		            AND (p.owner_user_id = g.grantee_user_id OR (p.owner_user_id = '' AND p.created_by = g.grantee_user_id))
		            AND (b.llm_model_id = g.llm_model_id
		              OR b.vision_llm_model_id = g.llm_model_id
		              OR b.task_llm_model_id = g.llm_model_id
		              OR (b.llm_model_id = '' AND us.default_llm_model_id = g.llm_model_id)
		              OR (b.vision_llm_model_id = '' AND us.default_vision_llm_model_id = g.llm_model_id))) AS bot_count
		   FROM user_llm_grants g
		   JOIN users u ON u.id = g.grantee_user_id
		  WHERE g.grantor_user_id = ? AND g.llm_model_id = ?
		  ORDER BY u.username ASC, g.created_at ASC`,
		grantorUserID, llmModelID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.LLMModelGrantInfo{}
	for rows.Next() {
		var item model.LLMModelGrantInfo
		var disabledInt int
		var createdAt int64
		if err := rows.Scan(
			&item.ID, &item.LLMModelID, &item.GranteeUserID,
			&item.GranteeUsername, &item.GranteeDisplayName, &disabledInt,
			&item.TokenLimit, &item.BudgetPeriod, &createdAt, &item.BotCount,
		); err != nil {
			return nil, err
		}
		item.GranteeDisabled = disabledInt != 0
		item.CreatedAt = fromNanos(createdAt)
		out = append(out, item)
	}
	return out, rows.Err()
}

// ListLLMGrantsForEndpoint returns all grants across all models on endpointID
// (owned by grantorUserID) so delete-endpoint warnings can list affected grantees.
func (s *SQLiteStore) ListLLMGrantsForEndpoint(ctx context.Context, grantorUserID, endpointID string) ([]model.LLMModelGrantInfo, error) {
	grantorUserID = strings.TrimSpace(grantorUserID)
	endpointID = strings.TrimSpace(endpointID)
	if _, err := s.GetLLMEndpointForOwner(ctx, grantorUserID, endpointID); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT g.id, g.llm_model_id, g.grantee_user_id, u.username, u.display_name, u.disabled, g.token_limit, g.budget_period, g.created_at
		   FROM user_llm_grants g
		   JOIN llm_models m ON m.id = g.llm_model_id
		   JOIN users u ON u.id = g.grantee_user_id
		  WHERE g.grantor_user_id = ? AND m.endpoint_id = ? AND m.owner_user_id = g.grantor_user_id
		  ORDER BY u.username ASC, g.created_at ASC`,
		grantorUserID, endpointID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.LLMModelGrantInfo{}
	for rows.Next() {
		var item model.LLMModelGrantInfo
		var disabledInt int
		var createdAt int64
		if err := rows.Scan(
			&item.ID, &item.LLMModelID, &item.GranteeUserID,
			&item.GranteeUsername, &item.GranteeDisplayName, &disabledInt,
			&item.TokenLimit, &item.BudgetPeriod, &createdAt,
		); err != nil {
			return nil, err
		}
		item.GranteeDisabled = disabledInt != 0
		item.CreatedAt = fromNanos(createdAt)
		out = append(out, item)
	}
	return out, rows.Err()
}

// ListLLMGrantsForGrantee returns all user_llm_grants rows granted to granteeUserID.
func (s *SQLiteStore) ListLLMGrantsForGrantee(ctx context.Context, granteeUserID string) ([]model.UserLLMGrant, error) {
	granteeUserID = strings.TrimSpace(granteeUserID)
	if granteeUserID == "" {
		return []model.UserLLMGrant{}, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, grantee_user_id, grantor_user_id, llm_model_id, token_limit, budget_period, created_at FROM user_llm_grants WHERE grantee_user_id = ? ORDER BY created_at ASC`,
		granteeUserID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.UserLLMGrant{}
	for rows.Next() {
		var g model.UserLLMGrant
		var createdAt int64
		if err := rows.Scan(&g.ID, &g.GranteeUserID, &g.GrantorUserID, &g.LLMModelID, &g.TokenLimit, &g.BudgetPeriod, &createdAt); err != nil {
			return nil, err
		}
		g.CreatedAt = fromNanos(createdAt)
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) scanDistinctUserIDs(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		if uid = strings.TrimSpace(uid); uid != "" {
			out = append(out, uid)
		}
	}
	return out, rows.Err()
}

// ListLLMGranteeUserIDsForModel returns active (non-disabled) users holding a
// live grant on modelRowID from its current owner.
func (s *SQLiteStore) ListLLMGranteeUserIDsForModel(ctx context.Context, modelRowID string) ([]string, error) {
	modelRowID = strings.TrimSpace(modelRowID)
	if modelRowID == "" {
		return nil, nil
	}
	return s.scanDistinctUserIDs(ctx,
		`SELECT DISTINCT g.grantee_user_id
		 FROM user_llm_grants g
		 JOIN llm_models m ON m.id = g.llm_model_id
		 JOIN users u ON u.id = g.grantee_user_id
		 WHERE g.llm_model_id = ? AND m.owner_user_id = g.grantor_user_id AND u.disabled = 0`,
		modelRowID,
	)
}

// ListLLMGranteeUserIDsForEndpoint returns active (non-disabled) users holding
// a live grant on any model belonging to endpointID from its current owner.
func (s *SQLiteStore) ListLLMGranteeUserIDsForEndpoint(ctx context.Context, endpointID string) ([]string, error) {
	endpointID = strings.TrimSpace(endpointID)
	if endpointID == "" {
		return nil, nil
	}
	return s.scanDistinctUserIDs(ctx,
		`SELECT DISTINCT g.grantee_user_id
		 FROM user_llm_grants g
		 JOIN llm_models m ON m.id = g.llm_model_id
		 JOIN users u ON u.id = g.grantee_user_id
		 WHERE m.endpoint_id = ? AND m.owner_user_id = g.grantor_user_id AND u.disabled = 0`,
		endpointID,
	)
}

// ListLLMGranteeUserIDsForGrantor returns active (non-disabled) users holding
// a live grant on any model owned by grantorUserID.
func (s *SQLiteStore) ListLLMGranteeUserIDsForGrantor(ctx context.Context, grantorUserID string) ([]string, error) {
	grantorUserID = strings.TrimSpace(grantorUserID)
	if grantorUserID == "" {
		return nil, nil
	}
	return s.scanDistinctUserIDs(ctx,
		`SELECT DISTINCT g.grantee_user_id
		 FROM user_llm_grants g
		 JOIN llm_models m ON m.id = g.llm_model_id
		 JOIN users u ON u.id = g.grantee_user_id
		 WHERE g.grantor_user_id = ? AND m.owner_user_id = g.grantor_user_id AND u.disabled = 0`,
		grantorUserID,
	)
}

// ListAccessibleLLMModels is the single authorization seam returning every LLM
// model (with its parent endpoint) that userID may use: both user-owned models
// and models granted via user_llm_grants (where the grantor owns the model).
func (s *SQLiteStore) ListAccessibleLLMModels(ctx context.Context, userID string) ([]model.AccessibleLLMModel, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return []model.AccessibleLLMModel{}, nil
	}
	endpoints, err := s.ListLLMEndpointsByOwner(ctx, userID)
	if err != nil {
		return nil, err
	}
	epByID := make(map[string]model.LLMEndpoint, len(endpoints))
	for _, ep := range endpoints {
		epByID[ep.ID] = ep
	}
	models, err := s.ListLLMModelsByOwner(ctx, userID)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(models))
	out := make([]model.AccessibleLLMModel, 0, len(models))
	for _, m := range models {
		ep, ok := epByID[m.EndpointID]
		if !ok {
			continue
		}
		seen[m.ID] = true
		out = append(out, model.AccessibleLLMModel{
			Model:    m,
			Endpoint: ep,
			Granted:  false,
		})
	}
	grants, err := s.ListLLMGrantsForGrantee(ctx, userID)
	if err != nil {
		return nil, err
	}
	grantors := map[string]*model.User{}
	for _, g := range grants {
		if seen[g.LLMModelID] {
			continue
		}
		gu, ok := grantors[g.GrantorUserID]
		if !ok {
			if fetched, uerr := s.GetUser(ctx, g.GrantorUserID); uerr == nil && fetched.IsAdmin() {
				uCopy := fetched
				gu = &uCopy
			}
			grantors[g.GrantorUserID] = gu
		}
		if gu == nil {
			continue
		}
		m, merr := s.GetLLMModel(ctx, g.LLMModelID)
		if merr != nil || m.OwnerUserID != g.GrantorUserID {
			continue
		}
		ep, eerr := s.GetLLMEndpoint(ctx, m.EndpointID)
		if eerr != nil || ep.OwnerUserID != g.GrantorUserID {
			continue
		}
		seen[m.ID] = true
		out = append(out, model.AccessibleLLMModel{
			Model:              m,
			Endpoint:           ep,
			Granted:            true,
			GrantorUserID:      g.GrantorUserID,
			GrantorUsername:    gu.Username,
			GrantorDisplayName: gu.DisplayName,
			TokenLimit:         g.TokenLimit,
			BudgetPeriod:       g.BudgetPeriod,
		})
	}
	return out, nil
}

// GetAccessibleLLMModel is the single lookup+authorization seam checking
// whether userID may use modelRowID (either owned by userID or granted via
// user_llm_grants by the model's owner). Returns ErrNotFound otherwise.
func (s *SQLiteStore) GetAccessibleLLMModel(ctx context.Context, userID, modelRowID string) (*model.AccessibleLLMModel, error) {
	userID = strings.TrimSpace(userID)
	modelRowID = strings.TrimSpace(modelRowID)
	if userID == "" || modelRowID == "" {
		return nil, ErrNotFound
	}
	m, err := s.GetLLMModelForOwner(ctx, userID, modelRowID)
	if err == nil {
		ep, eerr := s.GetLLMEndpoint(ctx, m.EndpointID)
		if eerr != nil {
			return nil, eerr
		}
		return &model.AccessibleLLMModel{
			Model:    m,
			Endpoint: ep,
			Granted:  false,
		}, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	var grantorID string
	var tokenLimit int64
	var budgetPeriod string
	gerr := s.db.QueryRowContext(ctx,
		`SELECT grantor_user_id, token_limit, budget_period FROM user_llm_grants WHERE grantee_user_id = ? AND llm_model_id = ?`,
		userID, modelRowID,
	).Scan(&grantorID, &tokenLimit, &budgetPeriod)
	if gerr != nil {
		if gerr == sql.ErrNoRows {
			return nil, ErrNotFound
		}
		return nil, gerr
	}
	grantor, uerr := s.GetUser(ctx, grantorID)
	if uerr != nil || !grantor.IsAdmin() {
		return nil, ErrNotFound
	}
	gm, merr := s.GetLLMModel(ctx, modelRowID)
	if merr != nil || gm.OwnerUserID != grantorID {
		return nil, ErrNotFound
	}
	ep, eerr := s.GetLLMEndpoint(ctx, gm.EndpointID)
	if eerr != nil || ep.OwnerUserID != grantorID {
		return nil, ErrNotFound
	}
	return &model.AccessibleLLMModel{
		Model:              gm,
		Endpoint:           ep,
		Granted:            true,
		GrantorUserID:      grantorID,
		GrantorUsername:    grantor.Username,
		GrantorDisplayName: grantor.DisplayName,
		TokenLimit:         tokenLimit,
		BudgetPeriod:       budgetPeriod,
	}, nil
}

// ListBotsUsingLLMModel returns all real bots in pods owned by ownerUserID
// that explicitly reference modelRowID as their chat or vision model.
func (s *SQLiteStore) ListBotsUsingLLMModel(ctx context.Context, ownerUserID, modelRowID string) ([]model.LLMBotReference, error) {
	ownerUserID = strings.TrimSpace(ownerUserID)
	modelRowID = strings.TrimSpace(modelRowID)
	if ownerUserID == "" || modelRowID == "" {
		return []model.LLMBotReference{}, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT b.id, b.name, b.display_name, b.pod_id, p.slug, p.display_name, b.llm_model_id, b.vision_llm_model_id, b.task_llm_model_id
		 FROM bots b
		 JOIN pods p ON p.id = b.pod_id
		 WHERE b.kind = ?
		   AND (p.owner_user_id = ? OR (p.owner_user_id = '' AND p.created_by = ?) OR (p.owner_user_id = '' AND p.created_by = '' AND EXISTS (SELECT 1 FROM users u WHERE u.id = ? AND u.role = 'admin' AND u.disabled = 0)))
		   AND (b.llm_model_id = ? OR b.vision_llm_model_id = ? OR b.task_llm_model_id = ?)
		 ORDER BY p.slug ASC, b.name ASC`,
		model.BotKindBot, ownerUserID, ownerUserID, ownerUserID, modelRowID, modelRowID, modelRowID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.LLMBotReference{}
	for rows.Next() {
		var r model.LLMBotReference
		var chatID, visionID, taskID string
		if err := rows.Scan(&r.BotID, &r.BotName, &r.BotDisplayName, &r.PodID, &r.PodSlug, &r.PodDisplayName, &chatID, &visionID, &taskID); err != nil {
			return nil, err
		}
		r.UsesChat = chatID == modelRowID
		r.UsesVision = visionID == modelRowID
		r.UsesTasks = taskID == modelRowID
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListBotsUsingLLMEndpoint returns all real bots in pods owned by ownerUserID
// that explicitly reference any model belonging to endpointID.
func (s *SQLiteStore) ListBotsUsingLLMEndpoint(ctx context.Context, ownerUserID, endpointID string) ([]model.LLMBotReference, error) {
	ownerUserID = strings.TrimSpace(ownerUserID)
	endpointID = strings.TrimSpace(endpointID)
	if ownerUserID == "" || endpointID == "" {
		return []model.LLMBotReference{}, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT b.id, b.name, b.display_name, b.pod_id, p.slug, p.display_name,
		        CASE WHEN b.llm_model_id IN (SELECT id FROM llm_models WHERE endpoint_id = ?) THEN 1 ELSE 0 END,
		        CASE WHEN b.vision_llm_model_id IN (SELECT id FROM llm_models WHERE endpoint_id = ?) THEN 1 ELSE 0 END,
		        CASE WHEN b.task_llm_model_id IN (SELECT id FROM llm_models WHERE endpoint_id = ?) THEN 1 ELSE 0 END
		 FROM bots b
		 JOIN pods p ON p.id = b.pod_id
		 WHERE b.kind = ?
		   AND (p.owner_user_id = ? OR (p.owner_user_id = '' AND p.created_by = ?) OR (p.owner_user_id = '' AND p.created_by = '' AND EXISTS (SELECT 1 FROM users u WHERE u.id = ? AND u.role = 'admin' AND u.disabled = 0)))
		   AND (b.llm_model_id IN (SELECT id FROM llm_models WHERE endpoint_id = ?)
		     OR b.vision_llm_model_id IN (SELECT id FROM llm_models WHERE endpoint_id = ?)
		     OR b.task_llm_model_id IN (SELECT id FROM llm_models WHERE endpoint_id = ?))
		 ORDER BY p.slug ASC, b.name ASC`,
		endpointID, endpointID, endpointID, model.BotKindBot, ownerUserID, ownerUserID, ownerUserID, endpointID, endpointID, endpointID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.LLMBotReference{}
	for rows.Next() {
		var r model.LLMBotReference
		var usesChat, usesVision, usesTasks int
		if err := rows.Scan(&r.BotID, &r.BotName, &r.BotDisplayName, &r.PodID, &r.PodSlug, &r.PodDisplayName, &usesChat, &usesVision, &usesTasks); err != nil {
			return nil, err
		}
		r.UsesChat = usesChat != 0
		r.UsesVision = usesVision != 0
		r.UsesTasks = usesTasks != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// HasSealedLLMEndpoints reports whether any llm_endpoints row currently stores
// a sealed api_key_enc or headers_enc ciphertext. Used to refuse silent
// re-keying when the server secrets keyfile is missing.
func (s *SQLiteStore) HasSealedLLMEndpoints(ctx context.Context) (bool, error) {
	var count int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM llm_endpoints WHERE api_key_enc != '' OR headers_enc != ''`,
	).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// CountLLMEndpointsAndModels returns the total number of configured LLM
// endpoints and models across the database (used by `ratchet doctor`).
func (s *SQLiteStore) CountLLMEndpointsAndModels(ctx context.Context) (int, int, error) {
	var epCount, modelCount int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM llm_endpoints`).Scan(&epCount); err != nil {
		return 0, 0, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM llm_models`).Scan(&modelCount); err != nil {
		return 0, 0, err
	}
	return epCount, modelCount, nil
}
