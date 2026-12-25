package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/llm"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/origin"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/google/uuid"
)

const (
	// MaxLLMEndpointsPerUser caps how many LLM endpoints one account may own.
	MaxLLMEndpointsPerUser = 50
	// MaxLLMModelsPerEndpoint caps how many models may be registered on one endpoint.
	MaxLLMModelsPerEndpoint = 200

	// Probe concurrency caps bound simultaneous outbound HTTP probes per user and
	// across the whole server.
	maxConcurrentLLMProbesPerUser = 2
	maxConcurrentLLMProbesGlobal  = 16

	// Persistence caps bound how much probe diagnostic text is stored in SQLite.
	maxPersistedTestErrorChars = 1200
	maxPersistedTestJSONBytes  = 8192

	// Draft test cache bounds (persists passing onboarding test-draft results onto
	// the newly created model without trusting client-supplied test verdicts).
	draftModelTestCacheTTL        = 5 * time.Minute
	draftModelTestCacheMaxEntries = 256
)

type cachedDraftModelTest struct {
	result    llm.ModelTestResult
	expiresAt time.Time
}

func draftModelTestKey(userID, baseURL, modelID string) string {
	return strings.TrimSpace(userID) + "\x00" + strings.TrimRight(strings.ToLower(strings.TrimSpace(baseURL)), "/") + "\x00" + strings.TrimSpace(modelID)
}

func (s *Server) recordDraftModelTest(userID, baseURL, modelID string, res llm.ModelTestResult) {
	key := draftModelTestKey(userID, baseURL, modelID)
	now := time.Now()
	s.llmDraftTestsMu.Lock()
	defer s.llmDraftTestsMu.Unlock()
	if res.Status != model.LLMTestStatusOK && res.Status != model.LLMTestStatusPartial {
		delete(s.llmDraftTests, key)
		return
	}
	if s.llmDraftTests == nil {
		s.llmDraftTests = make(map[string]cachedDraftModelTest)
	}
	for k, v := range s.llmDraftTests {
		if now.After(v.expiresAt) {
			delete(s.llmDraftTests, k)
		}
	}
	if len(s.llmDraftTests) >= draftModelTestCacheMaxEntries {
		var oldestKey string
		var oldestExp time.Time
		for k, v := range s.llmDraftTests {
			if oldestKey == "" || v.expiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = v.expiresAt
			}
		}
		if oldestKey != "" {
			delete(s.llmDraftTests, oldestKey)
		}
	}
	s.llmDraftTests[key] = cachedDraftModelTest{
		result:    res,
		expiresAt: now.Add(draftModelTestCacheTTL),
	}
}

func (s *Server) consumeDraftModelTest(userID, baseURL, modelID string) (llm.ModelTestResult, bool) {
	key := draftModelTestKey(userID, baseURL, modelID)
	s.llmDraftTestsMu.Lock()
	defer s.llmDraftTestsMu.Unlock()
	entry, ok := s.llmDraftTests[key]
	if !ok {
		return llm.ModelTestResult{}, false
	}
	delete(s.llmDraftTests, key)
	if time.Now().After(entry.expiresAt) {
		return llm.ModelTestResult{}, false
	}
	return entry.result, true
}

// publishAccountLLMUpdated notifies the given user's connected tabs/devices via
// SSE to refresh their /api/me and Account LLM state. Empty userIDs are ignored
// so events are never broadcast globally across unrelated accounts.
func (s *Server) publishAccountLLMUpdated(userIDs ...string) {
	if s.deps.Hub == nil || len(userIDs) == 0 {
		return
	}
	seen := make(map[string]struct{}, len(userIDs))
	for _, raw := range userIDs {
		uid := strings.TrimSpace(raw)
		if uid == "" {
			continue
		}
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}
		s.deps.Hub.Publish(model.SSEEvent{
			Type:    "account_llm_updated",
			UserID:  uid,
			Payload: map[string]any{},
		})
	}
}

var errLLMRequestInvalid = errors.New("invalid LLM request")

func (s *Server) registerAccountLLMRoutes(authed *http.ServeMux) {
	authed.HandleFunc("GET /api/account/llm", s.handleGetAccountLLM)
	authed.HandleFunc("GET /api/account/llm/usage", s.handleGetAccountLLMUsage)
	authed.HandleFunc("GET /api/account/llm/shared-usage", s.handleGetAccountSharedLLMUsage)
	authed.HandleFunc("PUT /api/account/llm/default", s.handleSetAccountLLMDefault)
	authed.HandleFunc("POST /api/account/llm/discover", s.handleDiscoverDraftLLMModels)
	authed.HandleFunc("POST /api/account/llm/test-draft", s.handleTestDraftLLM)

	authed.HandleFunc("POST /api/account/llm/endpoints", s.handleCreateLLMEndpoint)
	authed.HandleFunc("PUT /api/account/llm/endpoints/{id}", s.handleUpdateLLMEndpoint)
	authed.HandleFunc("DELETE /api/account/llm/endpoints/{id}", s.handleDeleteLLMEndpoint)
	authed.HandleFunc("GET /api/account/llm/endpoints/{id}/usage", s.handleGetLLMEndpointUsage)
	authed.HandleFunc("POST /api/account/llm/endpoints/{id}/test", s.handleTestLLMEndpoint)
	authed.HandleFunc("POST /api/account/llm/endpoints/{id}/discover", s.handleDiscoverLLMEndpointModels)

	authed.HandleFunc("POST /api/account/llm/models", s.handleCreateLLMModel)
	authed.HandleFunc("PUT /api/account/llm/models/{id}", s.handleUpdateLLMModel)
	authed.HandleFunc("DELETE /api/account/llm/models/{id}", s.handleDeleteLLMModel)
	authed.HandleFunc("GET /api/account/llm/models/{id}/usage", s.handleGetLLMModelUsage)
	authed.HandleFunc("POST /api/account/llm/models/{id}/test", s.handleTestLLMModel)
	authed.HandleFunc("GET /api/account/llm/models/{id}/grants", s.handleListLLMModelGrants)
	authed.HandleFunc("POST /api/account/llm/models/{id}/grants", s.handleCreateLLMModelGrant)
	authed.HandleFunc("PUT /api/account/llm/models/{id}/grants/{userID}", s.handleUpdateLLMModelGrantBudget)
	authed.HandleFunc("DELETE /api/account/llm/models/{id}/grants/{userID}", s.handleDeleteLLMModelGrant)
}

func (s *Server) secretsSealer() *secrets.Sealer {
	if s.deps.Secrets != nil {
		return s.deps.Secrets
	}
	s.fallbackSealerOnce.Do(func() {
		path := secrets.ResolveKeyPath(s.deps.Cfg.SecretsKeyFile, s.deps.Cfg.DataDir)
		if path != "" {
			sealer := secrets.NewFileSealer(path)
			if s.deps.Store != nil {
				sealer.SetHasSealedDataCheck(func() (bool, error) {
					return s.deps.Store.HasSealedLLMEndpoints(context.Background())
				})
			}
			s.fallbackSealer = sealer
		}
	})
	return s.fallbackSealer
}

func (s *Server) urlPolicyForUser(u model.User) llm.URLPolicy {
	return llm.URLPolicy{
		AllowPrivate: !u.Disabled && (u.IsAdmin() || u.AllowPrivateLLMEndpoints),
	}
}

// botOwnerUserIDForLLM resolves the user ID against whom LLM model access is
// checked for bots in pod. For legacy unowned pods (empty owner_user_id and
// created_by), only an active admin acting on the request resolves to their
// own user ID; non-admins never gain access.
func (s *Server) botOwnerUserIDForLLM(ctx context.Context, pod model.Pod) string {
	if id := strings.TrimSpace(pod.OwnerUserID); id != "" {
		return id
	}
	if id := strings.TrimSpace(pod.CreatedBy); id != "" {
		return id
	}
	if s.deps.UserFromContext != nil && s.deps.Store != nil {
		if uid := strings.TrimSpace(s.deps.UserFromContext(ctx)); uid != "" {
			if u, err := s.deps.Store.GetUser(ctx, uid); err == nil && u.IsAdmin() {
				return u.ID
			}
		}
	}
	return ""
}

func (s *Server) requireLLMProbeQuota(w http.ResponseWriter, userID string) (func(), bool) {
	s.llmProbeSemMu.Lock()
	if s.llmProbeInFlightByUser == nil {
		s.llmProbeInFlightByUser = map[string]int{}
	}
	if s.llmProbeInFlightByUser[userID] >= maxConcurrentLLMProbesPerUser {
		s.llmProbeSemMu.Unlock()
		writeError(w, http.StatusTooManyRequests, "too many concurrent LLM test/discovery requests — please wait for current checks to finish")
		return nil, false
	}
	if s.llmProbeInFlightGlobal >= maxConcurrentLLMProbesGlobal {
		s.llmProbeSemMu.Unlock()
		writeError(w, http.StatusTooManyRequests, "server is busy running LLM tests — please retry shortly")
		return nil, false
	}
	s.llmProbeInFlightByUser[userID]++
	s.llmProbeInFlightGlobal++
	s.llmProbeSemMu.Unlock()

	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			s.llmProbeSemMu.Lock()
			if s.llmProbeInFlightGlobal > 0 {
				s.llmProbeInFlightGlobal--
			}
			if cur := s.llmProbeInFlightByUser[userID]; cur <= 1 {
				delete(s.llmProbeInFlightByUser, userID)
			} else {
				s.llmProbeInFlightByUser[userID] = cur - 1
			}
			s.llmProbeSemMu.Unlock()
		})
	}

	if s.llmProbeRateLimit != nil && !s.llmProbeRateLimit.allowAndRecord(userID) {
		release()
		writeError(w, http.StatusTooManyRequests, "too many LLM test/discovery requests — please wait a minute")
		return nil, false
	}
	return release, true
}

func writeAccountLLMJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, status, payload)
}

func writeSecretsOrStoreError(w http.ResponseWriter, err error) {
	if errors.Is(err, secrets.ErrKeyUnavailable) || errors.Is(err, secrets.ErrDecryptFailed) {
		log.Printf("ratchet [ERROR] llm secrets error: %v", err)
		writeError(w, http.StatusInternalServerError, "server secrets key unavailable — contact administrator")
		return
	}
	if errors.Is(err, llm.ErrSSRFBlocked) || errors.Is(err, errLLMRequestInvalid) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if errors.Is(err, model.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	writeError(w, http.StatusInternalServerError, err.Error())
}

func truncatePersistedString(s string, maxChars int) string {
	s = strings.TrimSpace(s)
	if maxChars <= 0 || len(s) <= maxChars {
		return s
	}
	return s[:maxChars] + "… (truncated)"
}

func marshalBoundedModelTestJSON(res llm.ModelTestResult) string {
	raw, err := json.Marshal(res)
	if err == nil && len(raw) <= maxPersistedTestJSONBytes {
		return string(raw)
	}
	compact := map[string]any{
		"status":    res.Status,
		"tested_at": res.TestedAt,
		"truncated": true,
		"error":     truncatePersistedString(res.Error, 256),
		"checks": map[string]any{
			"completion": map[string]any{"ok": res.Checks.Completion.OK, "skipped": res.Checks.Completion.Skipped, "error": truncatePersistedString(res.Checks.Completion.Error, 256)},
			"tools":      map[string]any{"ok": res.Checks.Tools.OK, "skipped": res.Checks.Tools.Skipped, "error": truncatePersistedString(res.Checks.Tools.Error, 256)},
			"vision":     map[string]any{"ok": res.Checks.Vision.OK, "skipped": res.Checks.Vision.Skipped, "error": truncatePersistedString(res.Checks.Vision.Error, 256)},
		},
	}
	b, _ := json.Marshal(compact)
	return string(b)
}

type accountLLMSummaryData struct {
	DefaultID         string
	DefaultName       string
	DefaultVisionID   string
	DefaultVisionName string
	ModelCount        int
	Ready             bool
}

// accountLLMSummary computes the /api/me LLM fields for userID.
// Ready is true strictly when the user has a valid, enabled, accessible
// default LLM model whose parent endpoint is also enabled (no env fallback).
func (s *Server) accountLLMSummary(ctx context.Context, userID string) accountLLMSummaryData {
	var out accountLLMSummaryData
	if s.deps.Store == nil || strings.TrimSpace(userID) == "" {
		return out
	}
	accessible, err := s.deps.Store.ListAccessibleLLMModels(ctx, userID)
	if err == nil {
		for _, a := range accessible {
			if a.Model.Enabled && a.Endpoint.Enabled {
				out.ModelCount++
			}
		}
	}
	if us, uerr := s.deps.Store.GetUserSettings(ctx, userID); uerr == nil && us != nil {
		if strings.TrimSpace(us.DefaultLLMModelID) != "" {
			if acc, aerr := s.deps.Store.GetAccessibleLLMModel(ctx, userID, us.DefaultLLMModelID); aerr == nil && acc != nil && acc.Model.Enabled && acc.Endpoint.Enabled {
				out.DefaultID = acc.Model.ID
				out.DefaultName = acc.Model.DisplayName
				if out.DefaultName == "" {
					out.DefaultName = acc.Model.ModelID
				}
				out.Ready = true
			}
		}
		if strings.TrimSpace(us.DefaultVisionLLMModelID) != "" {
			if acc, aerr := s.deps.Store.GetAccessibleLLMModel(ctx, userID, us.DefaultVisionLLMModelID); aerr == nil && acc != nil && acc.Model.Enabled && acc.Endpoint.Enabled {
				out.DefaultVisionID = acc.Model.ID
				out.DefaultVisionName = acc.Model.DisplayName
				if out.DefaultVisionName == "" {
					out.DefaultVisionName = acc.Model.ModelID
				}
			}
		}
	}
	return out
}

// requireBotLLMReady enforces the Stage 2 onboarding/readiness API gate:
// when an llm.Router is active, requests to chat/compact/start tasks are
// rejected with 409 Conflict if no working LLM model is configured for the
// account (ErrNoLLMConfigured). When rejectPinnedUnavailable is true (e.g.
// manual compaction), explicitly pinned unavailable models also return 409.
func (s *Server) requireBotLLMReady(w http.ResponseWriter, r *http.Request, pod model.Pod, bot model.Bot, rejectPinnedUnavailable bool) bool {
	if s.deps.LLMRouter == nil {
		return true
	}
	_, err := s.deps.LLMRouter.ResolveBotModel(r.Context(), pod, bot, "chat")
	if err == nil {
		return true
	}
	if errors.Is(err, model.ErrNoLLMConfigured) {
		writeError(w, http.StatusConflict, "no working LLM model configured — set one up in Account → Models")
		return false
	}
	if rejectPinnedUnavailable && errors.Is(err, model.ErrBotModelUnavailable) {
		writeError(w, http.StatusConflict, err.Error())
		return false
	}
	if errors.Is(err, secrets.ErrKeyUnavailable) || errors.Is(err, secrets.ErrDecryptFailed) {
		log.Printf("ratchet [ERROR] llm secrets error during readiness check (%s/%s): %v", pod.Slug, bot.Name, err)
		writeError(w, http.StatusInternalServerError, "server secrets key unavailable — contact administrator")
		return false
	}
	return true
}

type accountLLMResponse struct {
	DefaultLLMModelID         string `json:"default_llm_model_id"`
	DefaultLLMModelName       string `json:"default_llm_model_name"`
	DefaultVisionLLMModelID   string `json:"default_vision_llm_model_id"`
	DefaultVisionLLMModelName string `json:"default_vision_llm_model_name"`
	// DefaultEndpointGroup is the endpoint_group of the configured default model
	// even while that model cannot be used (and DefaultLLMModelID is empty).
	DefaultEndpointGroup  string                      `json:"default_endpoint_group,omitempty"`
	LLMReady              bool                        `json:"llm_ready"`
	AllowPrivateEndpoints bool                        `json:"allow_private_endpoints"`
	CanShareModels        bool                        `json:"can_share_models"`
	ModelGrantCounts      map[string]int              `json:"model_grant_counts,omitempty"`
	BudgetAlertCount      int                         `json:"budget_alert_count,omitempty"`
	BudgetAlerts          []model.LLMBudgetNotice     `json:"budget_alerts,omitempty"`
	Endpoints             []model.LLMEndpoint         `json:"endpoints"`
	Models                []model.LLMModel            `json:"models"`
	GrantedModels         []model.GrantedLLMModelView `json:"granted_models"`
}

type budgetPauseActor interface {
	ResumeBudgetPausedForGrant(ctx context.Context, spenderUserID, llmModelID string) int
	ResumeBudgetPausedForUser(ctx context.Context, spenderUserID string) int
	ResumeBudgetPausedForBot(ctx context.Context, botID string) int
	ResumeBudgetPausedForPod(ctx context.Context, podID string) int
}

func (s *Server) resumeBudgetPausedForGrant(ctx context.Context, spenderUserID, llmModelID string) {
	if bpa, ok := s.deps.Actor.(budgetPauseActor); ok && bpa != nil {
		bpa.ResumeBudgetPausedForGrant(ctx, spenderUserID, llmModelID)
	}
}

func (s *Server) resumeBudgetPausedForUser(ctx context.Context, spenderUserID string) {
	if bpa, ok := s.deps.Actor.(budgetPauseActor); ok && bpa != nil {
		bpa.ResumeBudgetPausedForUser(ctx, spenderUserID)
	}
}

func (s *Server) resumeBudgetPausedForBot(ctx context.Context, botID string) {
	if bpa, ok := s.deps.Actor.(budgetPauseActor); ok && bpa != nil {
		bpa.ResumeBudgetPausedForBot(ctx, botID)
	}
}

func (s *Server) enrichGrantBudgetSpend(ctx context.Context, spenderUserID, modelRowID string, limit int64, period string, now time.Time) (int64, time.Time) {
	if limit <= 0 || s.deps.Store == nil {
		return 0, time.Time{}
	}
	_, fromDay, toDay, resetAt, ok := model.BudgetPeriodWindow(period, now)
	if !ok {
		return 0, time.Time{}
	}
	used, err := s.deps.Store.QueryGrantPeriodSpend(ctx, spenderUserID, modelRowID, fromDay, toDay)
	if err != nil {
		return 0, resetAt
	}
	return used, resetAt
}

func (s *Server) handleGetAccountLLM(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	endpoints, err := s.deps.Store.ListLLMEndpointsByOwner(r.Context(), u.ID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	models, err := s.deps.Store.ListLLMModelsByOwner(r.Context(), u.ID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	accessible, err := s.deps.Store.ListAccessibleLLMModels(r.Context(), u.ID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	// Assign response-scoped opaque endpoint_group tokens across own and
	// granted models so clients can detect cross-endpoint task configurations
	// without exposing endpoint_id or base_url on granted model views.
	epGroupByID := map[string]string{}
	epGroupFor := func(endpointID string) string {
		endpointID = strings.TrimSpace(endpointID)
		if endpointID == "" {
			return ""
		}
		if g, ok := epGroupByID[endpointID]; ok {
			return g
		}
		g := fmt.Sprintf("ep-%d", len(epGroupByID)+1)
		epGroupByID[endpointID] = g
		return g
	}
	for i := range models {
		models[i].EndpointGroup = epGroupFor(models[i].EndpointID)
	}
	now := time.Now().UTC()
	granted := []model.GrantedLLMModelView{}
	for _, a := range accessible {
		if a.Granted && a.Model.Enabled && a.Endpoint.Enabled {
			sharedBy := ""
			if a.GrantorUsername != "" {
				sharedBy = "@" + a.GrantorUsername
			} else if a.GrantorDisplayName != "" {
				sharedBy = a.GrantorDisplayName
			}
			used, resetAt := s.enrichGrantBudgetSpend(r.Context(), u.ID, a.Model.ID, a.TokenLimit, a.BudgetPeriod, now)
			granted = append(granted, model.GrantedLLMModelView{
				ID:                     a.Model.ID,
				ModelID:                a.Model.ModelID,
				DisplayName:            a.Model.DisplayName,
				SharedBy:               sharedBy,
				EndpointGroup:          epGroupFor(a.Endpoint.ID),
				ContextWindow:          a.Model.ContextWindow,
				MaxTokens:              a.Model.MaxTokens,
				SupportsTools:          a.Model.SupportsTools,
				SupportsVision:         a.Model.SupportsVision,
				DefaultReasoningEffort: a.Model.DefaultReasoningEffort,
				Enabled:                a.Model.Enabled,
				TokenLimit:             a.TokenLimit,
				BudgetPeriod:           a.BudgetPeriod,
				PeriodUsedTokens:       used,
				PeriodResetAt:          resetAt,
			})
		}
	}
	var grantCounts map[string]int
	var budgetAlerts []model.LLMBudgetNotice
	if u.IsAdmin() && len(models) > 0 {
		grantCounts = make(map[string]int, len(models))
		modelLabelByID := make(map[string]string, len(models))
		for _, m := range models {
			lbl := strings.TrimSpace(m.DisplayName)
			if lbl == "" {
				lbl = m.ModelID
			}
			modelLabelByID[m.ID] = lbl
			if ids, gerr := s.deps.Store.ListLLMGranteeUserIDsForModel(r.Context(), m.ID); gerr == nil && len(ids) > 0 {
				grantCounts[m.ID] = len(ids)
			}
		}
		dayKey, _, _, dayReset, _ := model.BudgetPeriodWindow(model.BudgetPeriodDay, now)
		monthKey, _, _, monthReset, _ := model.BudgetPeriodWindow(model.BudgetPeriodMonth, now)
		if notices, nerr := s.deps.Store.ListActiveBudgetNoticesForOwner(r.Context(), u.ID, []string{dayKey, monthKey}); nerr == nil && len(notices) > 0 {
			// Deduplicate per (grantee, model) keeping the highest severity
			// (limit beats warn80) so the badge count reflects distinct affected grants.
			bestByPair := map[string]model.LLMBudgetNotice{}
			order := []string{}
			for _, n := range notices {
				pairKey := n.GranteeUserID + "\x00" + n.LLMModelID
				prev, exists := bestByPair[pairKey]
				if !exists {
					order = append(order, pairKey)
				}
				if !exists || (prev.Threshold != model.BudgetNoticeThresholdLimit && n.Threshold == model.BudgetNoticeThresholdLimit) {
					bestByPair[pairKey] = n
				}
			}
			userCache := map[string]model.User{}
			budgetAlerts = make([]model.LLMBudgetNotice, 0, len(order))
			for _, pk := range order {
				n := bestByPair[pk]
				if lbl, ok := modelLabelByID[n.LLMModelID]; ok {
					n.ModelLabel = lbl
				} else {
					n.ModelLabel = "deleted model"
				}
				gu, cached := userCache[n.GranteeUserID]
				if !cached {
					if fetched, uerr := s.deps.Store.GetUser(r.Context(), n.GranteeUserID); uerr == nil {
						gu = fetched
					}
					userCache[n.GranteeUserID] = gu
				}
				n.GranteeUsername = gu.Username
				n.GranteeDisplayName = gu.DisplayName
				if n.BudgetPeriod == model.BudgetPeriodDay {
					n.ResetAt = dayReset
				} else if n.BudgetPeriod == model.BudgetPeriodMonth {
					n.ResetAt = monthReset
				}
				budgetAlerts = append(budgetAlerts, n)
			}
		}
	}
	sum := s.accountLLMSummary(r.Context(), u.ID)
	// The same stored-row lookup the router compares a task's model against.
	defaultEndpointID, _ := model.ResolveConfiguredModelEndpoint(r.Context(), s.deps.Store, u.ID, "")
	writeAccountLLMJSON(w, http.StatusOK, accountLLMResponse{
		DefaultEndpointGroup:      epGroupFor(defaultEndpointID),
		DefaultLLMModelID:         sum.DefaultID,
		DefaultLLMModelName:       sum.DefaultName,
		DefaultVisionLLMModelID:   sum.DefaultVisionID,
		DefaultVisionLLMModelName: sum.DefaultVisionName,
		LLMReady:                  sum.Ready,
		AllowPrivateEndpoints:     !u.Disabled && (u.IsAdmin() || u.AllowPrivateLLMEndpoints),
		CanShareModels:            !u.Disabled && u.IsAdmin(),
		ModelGrantCounts:          grantCounts,
		BudgetAlertCount:          len(budgetAlerts),
		BudgetAlerts:              budgetAlerts,
		Endpoints:                 endpoints,
		Models:                    models,
		GrantedModels:             granted,
	})
}

// validateSelectableTaskModel enforces server-side selection rules for a task
// model (both bot.task_llm_model_id and TaskCreateRequest.llm_model_id):
//   - accessible to the Pod owner (and also to the acting editor if distinct),
//   - model enabled and its endpoint enabled,
//   - model supports tool calling (SupportsTools == true).
//
// Error messages intentionally omit model names, wire IDs, and grantors so
// inaccessible models cannot be probed or enumerated.
func (s *Server) validateSelectableTaskModel(ctx context.Context, botOwnerID, actorUserID, modelRowID, fieldName string) (*model.AccessibleLLMModel, string) {
	modelRowID = strings.TrimSpace(modelRowID)
	if modelRowID == "" {
		return nil, ""
	}
	if s.deps.Store == nil {
		return nil, fieldName + " cannot be validated"
	}
	acc, err := s.deps.Store.GetAccessibleLLMModel(ctx, botOwnerID, modelRowID)
	if err != nil || acc == nil {
		return nil, "selected " + fieldName + " is not accessible to this account"
	}
	if actorUserID != "" && actorUserID != botOwnerID {
		if actorAcc, aerr := s.deps.Store.GetAccessibleLLMModel(ctx, actorUserID, modelRowID); aerr != nil || actorAcc == nil {
			return nil, "selected " + fieldName + " is not accessible to this account"
		}
	}
	if !acc.Model.Enabled || !acc.Endpoint.Enabled {
		return nil, "selected " + fieldName + " is disabled"
	}
	if !acc.Model.SupportsTools {
		return nil, "selected " + fieldName + " must support tool calling"
	}
	return acc, ""
}

type pinnedTaskModel struct {
	TaskID  string
	ModelID string
}

type crossEndpointState struct {
	ParentChatModelID string
	BotTaskModelID    string
	Share             bool
	OpenPinnedTasks   []pinnedTaskModel
}

type crossEndpointPolicyInput struct {
	OwnerUserID          string
	PodEncrypted         bool
	ActorIsOwner         bool
	ConfirmCrossEndpoint bool
	Before               crossEndpointState
	After                crossEndpointState
}

type crossEndpointPolicyDecision struct {
	Allowed             bool
	StatusCode          int
	Code                string
	Reason              string
	EnablingShare       bool
	HasChangedCrossPair bool
	NeedsOwner          bool
	NeedsConfirm        bool
}

type endpointPair struct {
	ParentModelID string
	TaskModelID   string
	ParentEP      string
	TaskEP        string
	Cross         bool
}

func buildEndpointPairings(ctx context.Context, st model.ConfiguredModelStore, ownerID string, stState crossEndpointState) map[string]endpointPair {
	out := make(map[string]endpointPair, 1+len(stState.OpenPinnedTasks))
	parentModelID := strings.TrimSpace(stState.ParentChatModelID)
	parentEP, parentOK := model.ResolveConfiguredModelEndpoint(ctx, st, ownerID, parentModelID)
	addPair := func(key, taskModelID string) {
		taskModelID = strings.TrimSpace(taskModelID)
		if taskModelID == "" {
			return
		}
		taskEP, taskOK := model.ResolveConfiguredModelEndpoint(ctx, st, ownerID, taskModelID)
		cross := !parentOK || !taskOK || parentEP != taskEP
		out[key] = endpointPair{
			ParentModelID: parentModelID,
			TaskModelID:   taskModelID,
			ParentEP:      parentEP,
			TaskEP:        taskEP,
			Cross:         cross,
		}
	}
	addPair("bot", stState.BotTaskModelID)
	for _, pt := range stState.OpenPinnedTasks {
		addPair("task:"+pt.TaskID, pt.ModelID)
	}
	return out
}

func crossPairChanged(before, after endpointPair, hadBefore bool) bool {
	if !hadBefore || !before.Cross {
		return true
	}
	if before.ParentEP == "" || before.TaskEP == "" || after.ParentEP == "" || after.TaskEP == "" {
		return before.ParentModelID != after.ParentModelID || before.TaskModelID != after.TaskModelID
	}
	return before.ParentEP != after.ParentEP || before.TaskEP != after.TaskEP
}

// evaluateCrossEndpointPolicy is the single policy evaluator for every write
// that creates or mutates a bot's chat model, a bot's task model, a bot's
// task_share_parent_context flag, or a newly created task's pinned model, as
// well as archive restore onto an encrypted Pod.
//
// It computes the resulting set of pairings:
//   - (parent chat endpoint, bot default task endpoint)
//   - (parent chat endpoint, each open pinned task's endpoint)
//
// If any resulting pairing is cross-endpoint AND differs from Before:
//   - on an encrypted Pod: strictly Pod-owner-only (403) and requires
//     confirm_cross_endpoint (409);
//   - on an unencrypted Pod: strictly Pod-owner-only (403) whenever resulting
//     Share is true, allowed to editors when resulting Share is false.
//
// Turning Share ON is strictly Pod-owner-only everywhere (plus confirmation on
// encrypted Pods); turning Share OFF is allowed without elevating privilege.
func evaluateCrossEndpointPolicy(ctx context.Context, st model.ConfiguredModelStore, in crossEndpointPolicyInput) crossEndpointPolicyDecision {
	beforePairs := buildEndpointPairings(ctx, st, in.OwnerUserID, in.Before)
	afterPairs := buildEndpointPairings(ctx, st, in.OwnerUserID, in.After)

	enablingShare := !in.Before.Share && in.After.Share
	hasChangedCross := false
	for k, afterPair := range afterPairs {
		if !afterPair.Cross {
			continue
		}
		beforePair, hadBefore := beforePairs[k]
		if crossPairChanged(beforePair, afterPair, hadBefore) {
			hasChangedCross = true
			break
		}
	}

	needsOwner := enablingShare || (hasChangedCross && (in.PodEncrypted || in.After.Share))
	needsConfirm := in.PodEncrypted && (enablingShare || hasChangedCross)

	dec := crossEndpointPolicyDecision{
		Allowed:             true,
		EnablingShare:       enablingShare,
		HasChangedCrossPair: hasChangedCross,
		NeedsOwner:          needsOwner,
		NeedsConfirm:        needsConfirm,
	}
	if needsOwner && !in.ActorIsOwner {
		dec.Allowed = false
		dec.StatusCode = http.StatusForbidden
		switch {
		case enablingShare:
			dec.Reason = "Only the Pod owner may enable cross-endpoint parent context sharing."
		case in.PodEncrypted:
			dec.Reason = "Only the Pod owner may configure or change a cross-endpoint task model pairing on an encrypted Pod."
		default:
			dec.Reason = "Only the Pod owner may change a cross-endpoint task model while parent context sharing is enabled."
		}
		return dec
	}
	if needsConfirm && !in.ConfirmCrossEndpoint {
		dec.Allowed = false
		dec.StatusCode = http.StatusConflict
		dec.Code = "cross_endpoint_confirmation_required"
		dec.Reason = "Explicit confirmation is required before sending task context to a different model endpoint on an encrypted Pod."
		return dec
	}
	return dec
}

func writeCrossEndpointPolicyError(w http.ResponseWriter, dec crossEndpointPolicyDecision) {
	if dec.Code != "" {
		writeJSON(w, dec.StatusCode, map[string]any{
			"error": dec.Reason,
			"code":  dec.Code,
		})
		return
	}
	writeError(w, dec.StatusCode, dec.Reason)
}

func (s *Server) openPinnedTasksForBot(ctx context.Context, botID string) []pinnedTaskModel {
	if s.deps.Store == nil || strings.TrimSpace(botID) == "" {
		return nil
	}
	tasks, err := s.deps.Store.ListTasksByParent(ctx, botID)
	if err != nil || len(tasks) == 0 {
		return nil
	}
	var out []pinnedTaskModel
	for _, t := range tasks {
		if t.TaskStatus == model.TaskStatusOpen && strings.TrimSpace(t.LLMModelID) != "" {
			out = append(out, pinnedTaskModel{TaskID: t.ID, ModelID: strings.TrimSpace(t.LLMModelID)})
		}
	}
	return out
}

func (s *Server) actingUserID(ctx context.Context) string {
	if s.deps.UserFromContext == nil {
		return ""
	}
	u := s.resolveUserReadOnly(ctx, s.deps.UserFromContext(ctx))
	return strings.TrimSpace(u.ID)
}

// isStrictPodOwner reports whether actorUserID is strictly an owner of pod
// (matching pod.OwnerUserID or holding PodRoleOwner in pod_members), with no
// admin fallback and no editor fallback.
func (s *Server) isStrictPodOwner(ctx context.Context, pod model.Pod, actorUserID string) bool {
	actorUserID = strings.TrimSpace(actorUserID)
	if actorUserID == "" {
		return false
	}
	if ownerID := strings.TrimSpace(pod.OwnerUserID); ownerID != "" && ownerID == actorUserID {
		return true
	}
	if s.deps.Store != nil && strings.TrimSpace(pod.ID) != "" {
		if ok, err := s.deps.Store.CheckPodAccess(ctx, actorUserID, pod.ID, model.PodRoleOwner); err == nil && ok {
			return true
		}
	}
	return false
}

func (s *Server) handleSetAccountLLMDefault(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	var req struct {
		LLMModelID       *string `json:"llm_model_id"`
		VisionLLMModelID *string `json:"vision_llm_model_id"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	validateAccessible := func(modelID string, label string) bool {
		if modelID == "" {
			return true
		}
		acc, err := s.deps.Store.GetAccessibleLLMModel(r.Context(), u.ID, modelID)
		if err != nil {
			if errors.Is(err, model.ErrNotFound) {
				writeError(w, http.StatusNotFound, "model not found")
				return false
			}
			s.writeStoreError(w, err)
			return false
		}
		if !acc.Model.Enabled || !acc.Endpoint.Enabled {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("cannot set a disabled model or endpoint as account %s", label))
			return false
		}
		return true
	}

	// Preserve legacy `{}` clearing llm_model_id when neither field is present.
	setDefault := req.LLMModelID != nil || req.VisionLLMModelID == nil
	if setDefault {
		modelID := ""
		if req.LLMModelID != nil {
			modelID = strings.TrimSpace(*req.LLMModelID)
		}
		if !validateAccessible(modelID, "default") {
			return
		}
		if err := s.deps.Store.SetUserDefaultLLMModel(r.Context(), u.ID, modelID); err != nil {
			s.writeStoreError(w, err)
			return
		}
	}
	if req.VisionLLMModelID != nil {
		visionID := strings.TrimSpace(*req.VisionLLMModelID)
		if !validateAccessible(visionID, "default vision model") {
			return
		}
		if err := s.deps.Store.SetUserDefaultVisionLLMModel(r.Context(), u.ID, visionID); err != nil {
			s.writeStoreError(w, err)
			return
		}
	}
	s.publishAccountLLMUpdated(u.ID)
	s.resumeBudgetPausedForUser(r.Context(), u.ID)
	sum := s.accountLLMSummary(r.Context(), u.ID)
	writeAccountLLMJSON(w, http.StatusOK, map[string]any{
		"default_llm_model_id":          sum.DefaultID,
		"default_llm_model_name":        sum.DefaultName,
		"default_vision_llm_model_id":   sum.DefaultVisionID,
		"default_vision_llm_model_name": sum.DefaultVisionName,
		"llm_ready":                     sum.Ready,
	})
}

type llmEndpointMutationRequest struct {
	Name          string            `json:"name"`
	APIType       string            `json:"api_type"`
	BaseURL       string            `json:"base_url"`
	APIKey        *string           `json:"api_key,omitempty"`
	ClearAPIKey   bool              `json:"clear_api_key,omitempty"`
	Headers       map[string]string `json:"headers,omitempty"`
	ClearHeaders  bool              `json:"clear_headers,omitempty"`
	MaxConcurrent *int              `json:"max_concurrent,omitempty"`
	Enabled       *bool             `json:"enabled,omitempty"`
}

func cleanHeadersMap(in map[string]string) (map[string]string, []string) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(in))
	names := make([]string, 0, len(in))
	for k, v := range in {
		name := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		if name == "" || val == "" {
			continue
		}
		if strings.EqualFold(name, "Host") || strings.EqualFold(name, "Content-Length") || strings.EqualFold(name, "Authorization") {
			continue
		}
		out[name] = val
		names = append(names, name)
	}
	if len(out) == 0 {
		return nil, nil
	}
	sort.Strings(names)
	return out, names
}

func (s *Server) sealEndpointAPIKey(ownerUserID, endpointID, rawKey string) (enc, hint string, err error) {
	key := strings.TrimSpace(rawKey)
	if len(key) >= 7 && strings.EqualFold(key[:7], "bearer ") {
		key = strings.TrimSpace(key[7:])
	}
	if key == "" {
		return "", "", nil
	}
	sealer := s.secretsSealer()
	if sealer == nil {
		return "", "", fmt.Errorf("%w: secrets sealer not configured", secrets.ErrKeyUnavailable)
	}
	enc, err = sealer.Seal(key, secrets.EndpointAAD(ownerUserID, endpointID, "api_key"))
	if err != nil {
		return "", "", err
	}
	return enc, secrets.MaskAPIKey(key), nil
}

func (s *Server) sealEndpointHeaders(ownerUserID, endpointID string, headers map[string]string) (enc string, names []string, err error) {
	cleaned, names := cleanHeadersMap(headers)
	if len(cleaned) == 0 {
		return "", nil, nil
	}
	sealer := s.secretsSealer()
	if sealer == nil {
		return "", nil, fmt.Errorf("%w: secrets sealer not configured", secrets.ErrKeyUnavailable)
	}
	raw, err := json.Marshal(cleaned)
	if err != nil {
		return "", nil, err
	}
	enc, err = sealer.Seal(string(raw), secrets.EndpointAAD(ownerUserID, endpointID, "headers"))
	if err != nil {
		return "", nil, err
	}
	return enc, names, nil
}

func (s *Server) openEndpointSecrets(ep model.LLMEndpoint) (apiKey string, headers map[string]string, err error) {
	if ep.APIKeyEnc == "" && ep.HeadersEnc == "" {
		return "", nil, nil
	}
	sealer := s.secretsSealer()
	if sealer == nil {
		return "", nil, fmt.Errorf("%w: secrets sealer not configured", secrets.ErrKeyUnavailable)
	}
	if ep.APIKeyEnc != "" {
		apiKey, err = sealer.Open(ep.APIKeyEnc, secrets.EndpointAAD(ep.OwnerUserID, ep.ID, "api_key"))
		if err != nil {
			return "", nil, err
		}
	}
	if ep.HeadersEnc != "" {
		raw, oerr := sealer.Open(ep.HeadersEnc, secrets.EndpointAAD(ep.OwnerUserID, ep.ID, "headers"))
		if oerr != nil {
			return "", nil, oerr
		}
		if strings.TrimSpace(raw) != "" {
			if jerr := json.Unmarshal([]byte(raw), &headers); jerr != nil {
				return "", nil, jerr
			}
		}
	}
	return apiKey, headers, nil
}

func (s *Server) handleCreateLLMEndpoint(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	var req llmEndpointMutationRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeError(w, http.StatusBadRequest, "endpoint name is required")
		return
	}
	apiType := strings.TrimSpace(req.APIType)
	if apiType == "" {
		apiType = model.LLMAPITypeOpenAIChat
	}
	if apiType != model.LLMAPITypeOpenAIChat {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("unsupported api_type %q (only %q is supported)", apiType, model.LLMAPITypeOpenAIChat))
		return
	}
	normURL, err := llm.ValidateEndpointURL(r.Context(), req.BaseURL, s.urlPolicyForUser(u))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	maxConc := 0
	if req.MaxConcurrent != nil {
		if *req.MaxConcurrent < 0 || *req.MaxConcurrent > 64 {
			writeError(w, http.StatusBadRequest, "max_concurrent must be between 0 and 64")
			return
		}
		maxConc = *req.MaxConcurrent
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	epID := uuid.NewString()
	var keyEnc, keyHint string
	if req.APIKey != nil && strings.TrimSpace(*req.APIKey) != "" {
		keyEnc, keyHint, err = s.sealEndpointAPIKey(u.ID, epID, *req.APIKey)
		if err != nil {
			writeSecretsOrStoreError(w, err)
			return
		}
	}
	var hdrEnc string
	var hdrNames []string
	if len(req.Headers) > 0 {
		hdrEnc, hdrNames, err = s.sealEndpointHeaders(u.ID, epID, req.Headers)
		if err != nil {
			writeSecretsOrStoreError(w, err)
			return
		}
	}

	created, err := s.deps.Store.CreateLLMEndpointWithLimit(r.Context(), model.LLMEndpoint{
		ID:            epID,
		OwnerUserID:   u.ID,
		Name:          name,
		APIType:       apiType,
		BaseURL:       normURL,
		APIKeyEnc:     keyEnc,
		APIKeyHint:    keyHint,
		HeadersEnc:    hdrEnc,
		HeaderNames:   hdrNames,
		MaxConcurrent: maxConc,
		Enabled:       enabled,
	}, MaxLLMEndpointsPerUser)
	if err != nil {
		if errors.Is(err, store.ErrLLMLimitReached) {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("endpoint limit reached (maximum %d endpoints per account)", MaxLLMEndpointsPerUser))
			return
		}
		s.writeStoreError(w, err)
		return
	}
	s.publishAccountLLMUpdated(u.ID)
	writeAccountLLMJSON(w, http.StatusCreated, created)
}

func (s *Server) handleUpdateLLMEndpoint(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	existing, err := s.deps.Store.GetLLMEndpointForOwner(r.Context(), u.ID, id)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		s.writeStoreError(w, err)
		return
	}

	var req llmEndpointMutationRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// What is as it was found is not named, as in botChange: the page sends it along.
	var change model.LLMEndpointChange
	if name := strings.TrimSpace(req.Name); name != "" {
		named(&change.Name, existing.Name, name)
	}
	if strings.TrimSpace(req.APIType) != "" {
		if strings.TrimSpace(req.APIType) != model.LLMAPITypeOpenAIChat {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("unsupported api_type %q", req.APIType))
			return
		}
		named(&change.APIType, existing.APIType, strings.TrimSpace(req.APIType))
	}
	if strings.TrimSpace(req.BaseURL) != "" {
		normURL, verr := llm.ValidateEndpointURL(r.Context(), req.BaseURL, s.urlPolicyForUser(u))
		if verr != nil {
			writeError(w, http.StatusBadRequest, verr.Error())
			return
		}
		named(&change.BaseURL, existing.BaseURL, normURL)
	}
	if req.ClearAPIKey {
		change.APIKey = &model.SealedAPIKey{}
	} else if req.APIKey != nil && strings.TrimSpace(*req.APIKey) != "" {
		keyEnc, keyHint, serr := s.sealEndpointAPIKey(u.ID, existing.ID, *req.APIKey)
		if serr != nil {
			writeSecretsOrStoreError(w, serr)
			return
		}
		change.APIKey = &model.SealedAPIKey{Enc: keyEnc, Hint: keyHint}
	}
	if req.ClearHeaders {
		change.Headers = &model.SealedHeaders{}
	} else if req.Headers != nil {
		hdrEnc, hdrNames, serr := s.sealEndpointHeaders(u.ID, existing.ID, req.Headers)
		if serr != nil {
			writeSecretsOrStoreError(w, serr)
			return
		}
		change.Headers = &model.SealedHeaders{Enc: hdrEnc, Names: hdrNames}
	}
	if req.MaxConcurrent != nil {
		if *req.MaxConcurrent < 0 || *req.MaxConcurrent > 64 {
			writeError(w, http.StatusBadRequest, "max_concurrent must be between 0 and 64")
			return
		}
		named(&change.MaxConcurrent, existing.MaxConcurrent, *req.MaxConcurrent)
	}
	if req.Enabled != nil {
		named(&change.Enabled, existing.Enabled, *req.Enabled)
	}

	before, updated, err := s.deps.Store.EditLLMEndpoint(r.Context(), u.ID, existing.ID, func(cur model.LLMEndpoint) (model.LLMEndpointChange, error) {
		return change, checkEndpointOrigin(existing, cur, change)
	})
	switch {
	case errors.Is(err, errOriginNeedsCredentials):
		writeError(w, http.StatusBadRequest, err.Error())
		return
	case errors.Is(err, errChangedMeanwhile):
		writeError(w, http.StatusConflict, err.Error())
		return
	case err != nil:
		s.writeStoreError(w, err)
		return
	}
	if s.deps.LLMRouter != nil {
		s.deps.LLMRouter.InvalidateEndpoint(updated.ID)
	}
	// Endpoint enable/disable affects the owner and any live grantees of its models.
	if updated.Enabled != before.Enabled {
		grantees, _ := s.deps.Store.ListLLMGranteeUserIDsForEndpoint(r.Context(), updated.ID)
		s.publishAccountLLMUpdated(append([]string{u.ID}, grantees...)...)
	} else {
		s.publishAccountLLMUpdated(u.ID)
	}
	writeAccountLLMJSON(w, http.StatusOK, updated)
}

var errOriginNeedsCredentials = errors.New("changing endpoint base_url origin requires replacing or clearing stored credentials in the same request")

// checkEndpointOrigin says whether change, of a request that found the endpoint as found,
// may be made to cur, the endpoint as it is now: a stored key or header goes to no other
// origin than the one it was stored for, whichever requests brought the two.
func checkEndpointOrigin(found, cur model.LLMEndpoint, change model.LLMEndpointChange) error {
	if change.BaseURL != nil {
		if !origin.Same(*change.BaseURL, cur.BaseURL) && (cur.APIKeyEnc != "" && change.APIKey == nil || cur.HeadersEnc != "" && change.Headers == nil) {
			return errOriginNeedsCredentials
		}
		return nil
	}
	if (change.APIKey != nil && change.APIKey.Enc != "" || change.Headers != nil && change.Headers.Enc != "") && !origin.Same(found.BaseURL, cur.BaseURL) {
		return errChangedMeanwhile // the key or header is for the origin that was found
	}
	return nil
}

func (s *Server) handleDeleteLLMEndpoint(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	resetBots := r.URL.Query().Get("reset_bots") == "1" || strings.EqualFold(r.URL.Query().Get("reset_bots"), "true")
	// Snapshot live grantees before deletion cascades user_llm_grants.
	grantees, _ := s.deps.Store.ListLLMGranteeUserIDsForEndpoint(r.Context(), id)
	if err := s.deps.Store.DeleteLLMEndpoint(r.Context(), u.ID, id, resetBots); err != nil {
		if errors.Is(err, model.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		s.writeStoreError(w, err)
		return
	}
	if s.deps.LLMRouter != nil {
		s.deps.LLMRouter.InvalidateEndpoint(id)
	}
	s.publishAccountLLMUpdated(append([]string{u.ID}, grantees...)...)
	writeAccountLLMJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleGetLLMEndpointUsage(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if _, err := s.deps.Store.GetLLMEndpointForOwner(r.Context(), u.ID, id); err != nil {
		if errors.Is(err, model.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		s.writeStoreError(w, err)
		return
	}
	bots, err := s.deps.Store.ListBotsUsingLLMEndpoint(r.Context(), u.ID, id)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	grants := []model.LLMModelGrantInfo{}
	if u.IsAdmin() {
		if g, _ := s.deps.Store.ListLLMGrantsForEndpoint(r.Context(), u.ID, id); g != nil {
			grants = g
		}
	}
	writeAccountLLMJSON(w, http.StatusOK, map[string]any{"bots": bots, "grants": grants})
}

func (s *Server) handleTestLLMEndpoint(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	release, ok := s.requireLLMProbeQuota(w, u.ID)
	if !ok {
		return
	}
	defer release()
	id := strings.TrimSpace(r.PathValue("id"))
	ep, err := s.deps.Store.GetLLMEndpointForOwner(r.Context(), u.ID, id)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		s.writeStoreError(w, err)
		return
	}
	apiKey, headers, err := s.openEndpointSecrets(ep)
	if err != nil {
		writeSecretsOrStoreError(w, err)
		return
	}
	res := llm.TestEndpoint(r.Context(), llm.ProbeEndpointConfig{
		APIType: ep.APIType,
		BaseURL: ep.BaseURL,
		APIKey:  apiKey,
		Headers: headers,
		Policy:  s.urlPolicyForUser(u),
	})
	status := model.LLMTestStatusError
	if res.OK {
		status = model.LLMTestStatusOK
	}
	_ = s.deps.Store.UpdateLLMEndpointTestResult(r.Context(), ep.ID, status, truncatePersistedString(res.Error, maxPersistedTestErrorChars), time.Now().UTC())
	writeAccountLLMJSON(w, http.StatusOK, res)
}

func (s *Server) handleDiscoverLLMEndpointModels(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	release, ok := s.requireLLMProbeQuota(w, u.ID)
	if !ok {
		return
	}
	defer release()
	id := strings.TrimSpace(r.PathValue("id"))
	ep, err := s.deps.Store.GetLLMEndpointForOwner(r.Context(), u.ID, id)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		s.writeStoreError(w, err)
		return
	}
	apiKey, headers, err := s.openEndpointSecrets(ep)
	if err != nil {
		writeSecretsOrStoreError(w, err)
		return
	}
	res, derr := llm.DiscoverModels(r.Context(), llm.ProbeEndpointConfig{
		APIType: ep.APIType,
		BaseURL: ep.BaseURL,
		APIKey:  apiKey,
		Headers: headers,
		Policy:  s.urlPolicyForUser(u),
	})
	if derr != nil {
		status := http.StatusBadGateway
		if errors.Is(derr, llm.ErrSSRFBlocked) {
			status = http.StatusBadRequest
		}
		writeError(w, status, derr.Error())
		return
	}
	writeAccountLLMJSON(w, http.StatusOK, res)
}

type llmDraftProbeRequest struct {
	EndpointID             string            `json:"endpoint_id,omitempty"`
	APIType                string            `json:"api_type,omitempty"`
	BaseURL                string            `json:"base_url,omitempty"`
	APIKey                 string            `json:"api_key,omitempty"`
	ClearAPIKey            bool              `json:"clear_api_key,omitempty"`
	Headers                map[string]string `json:"headers,omitempty"`
	ClearHeaders           bool              `json:"clear_headers,omitempty"`
	ModelID                string            `json:"model_id,omitempty"`
	DefaultReasoningEffort string            `json:"default_reasoning_effort,omitempty"`
	IncludeVision          bool              `json:"include_vision,omitempty"`
}

func (s *Server) resolveDraftProbeConfig(ctx context.Context, u model.User, req llmDraftProbeRequest) (llm.ProbeEndpointConfig, error) {
	cleanedHeaders, _ := cleanHeadersMap(req.Headers)
	effort, eerr := normalizeReasoningEffort(req.DefaultReasoningEffort)
	if eerr != nil {
		return llm.ProbeEndpointConfig{}, fmt.Errorf("%w: %s", errLLMRequestInvalid, eerr.Error())
	}
	cfg := llm.ProbeEndpointConfig{
		APIType:         strings.TrimSpace(req.APIType),
		BaseURL:         strings.TrimSpace(req.BaseURL),
		APIKey:          strings.TrimSpace(req.APIKey),
		Headers:         cleanedHeaders,
		Policy:          s.urlPolicyForUser(u),
		ReasoningEffort: effort,
	}
	if req.EndpointID != "" {
		ep, err := s.deps.Store.GetLLMEndpointForOwner(ctx, u.ID, req.EndpointID)
		if err != nil {
			return llm.ProbeEndpointConfig{}, err
		}
		if cfg.APIType == "" {
			cfg.APIType = ep.APIType
		}
		if cfg.BaseURL == "" {
			cfg.BaseURL = ep.BaseURL
		}
		// Only inherit stored write-only credentials when targeting the exact
		// same origin (scheme + host + port) as the saved endpoint AND the
		// caller did not request clearing them; otherwise callers must supply
		// credentials explicitly in the draft request.
		wantKey := !req.ClearAPIKey && cfg.APIKey == ""
		wantHeaders := !req.ClearHeaders && len(cfg.Headers) == 0
		if (wantKey || wantHeaders) && origin.Same(cfg.BaseURL, ep.BaseURL) {
			storedKey, storedHeaders, err := s.openEndpointSecrets(ep)
			if err != nil {
				return llm.ProbeEndpointConfig{}, err
			}
			if wantKey {
				cfg.APIKey = storedKey
			}
			if wantHeaders {
				cfg.Headers = storedHeaders
			}
		}
	}
	if cfg.APIType == "" {
		cfg.APIType = model.LLMAPITypeOpenAIChat
	}
	if cfg.APIType != model.LLMAPITypeOpenAIChat {
		return llm.ProbeEndpointConfig{}, fmt.Errorf("%w: unsupported api_type %q", errLLMRequestInvalid, cfg.APIType)
	}
	return cfg, nil
}

func (s *Server) handleDiscoverDraftLLMModels(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	release, ok := s.requireLLMProbeQuota(w, u.ID)
	if !ok {
		return
	}
	defer release()
	var req llmDraftProbeRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cfg, err := s.resolveDraftProbeConfig(r.Context(), u, req)
	if err != nil {
		writeSecretsOrStoreError(w, err)
		return
	}
	res, derr := llm.DiscoverModels(r.Context(), cfg)
	if derr != nil {
		status := http.StatusBadGateway
		if errors.Is(derr, llm.ErrSSRFBlocked) {
			status = http.StatusBadRequest
		}
		writeError(w, status, derr.Error())
		return
	}
	writeAccountLLMJSON(w, http.StatusOK, res)
}

func (s *Server) handleTestDraftLLM(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	release, ok := s.requireLLMProbeQuota(w, u.ID)
	if !ok {
		return
	}
	defer release()
	var req llmDraftProbeRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cfg, err := s.resolveDraftProbeConfig(r.Context(), u, req)
	if err != nil {
		writeSecretsOrStoreError(w, err)
		return
	}
	if strings.TrimSpace(req.ModelID) == "" {
		res := llm.TestEndpoint(r.Context(), cfg)
		writeAccountLLMJSON(w, http.StatusOK, res)
		return
	}
	res := llm.TestModel(r.Context(), cfg, req.ModelID, req.IncludeVision)
	s.recordDraftModelTest(u.ID, cfg.BaseURL, req.ModelID, res)
	writeAccountLLMJSON(w, http.StatusOK, res)
}

type llmModelMutationRequest struct {
	EndpointID             string  `json:"endpoint_id,omitempty"`
	ModelID                string  `json:"model_id,omitempty"`
	DisplayName            *string `json:"display_name,omitempty"`
	ContextWindow          *int    `json:"context_window,omitempty"`
	MaxTokens              *int    `json:"max_tokens,omitempty"`
	SupportsTools          *bool   `json:"supports_tools,omitempty"`
	SupportsVision         *bool   `json:"supports_vision,omitempty"`
	DefaultReasoningEffort *string `json:"default_reasoning_effort,omitempty"`
	Enabled                *bool   `json:"enabled,omitempty"`
}

func normalizeReasoningEffort(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "", "low", "medium", "high":
		return v, nil
	default:
		return "", fmt.Errorf("default_reasoning_effort must be empty, low, medium, or high")
	}
}

func (s *Server) handleCreateLLMModel(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	var req llmModelMutationRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	endpointID := strings.TrimSpace(req.EndpointID)
	modelID := strings.TrimSpace(req.ModelID)
	if endpointID == "" || modelID == "" {
		writeError(w, http.StatusBadRequest, "endpoint_id and model_id are required")
		return
	}
	displayName := modelID
	if req.DisplayName != nil && strings.TrimSpace(*req.DisplayName) != "" {
		displayName = strings.TrimSpace(*req.DisplayName)
	}
	ctxWin := 0
	if req.ContextWindow != nil {
		if *req.ContextWindow < 0 {
			writeError(w, http.StatusBadRequest, "context_window must be >= 0")
			return
		}
		ctxWin = *req.ContextWindow
	}
	maxTok := 0
	if req.MaxTokens != nil {
		if *req.MaxTokens < 0 {
			writeError(w, http.StatusBadRequest, "max_tokens must be >= 0")
			return
		}
		maxTok = *req.MaxTokens
	}
	supportsTools := true
	if req.SupportsTools != nil {
		supportsTools = *req.SupportsTools
	}
	supportsVision := false
	if req.SupportsVision != nil {
		supportsVision = *req.SupportsVision
	}
	effort := ""
	if req.DefaultReasoningEffort != nil {
		var err error
		effort, err = normalizeReasoningEffort(*req.DefaultReasoningEffort)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	created, err := s.deps.Store.CreateLLMModelWithLimit(r.Context(), model.LLMModel{
		EndpointID:             endpointID,
		OwnerUserID:            u.ID,
		ModelID:                modelID,
		DisplayName:            displayName,
		ContextWindow:          ctxWin,
		MaxTokens:              maxTok,
		SupportsTools:          supportsTools,
		SupportsVision:         supportsVision,
		DefaultReasoningEffort: effort,
		Enabled:                enabled,
	}, MaxLLMModelsPerEndpoint)
	if err != nil {
		if errors.Is(err, store.ErrLLMLimitReached) {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("model limit reached (maximum %d models per endpoint)", MaxLLMModelsPerEndpoint))
			return
		}
		if errors.Is(err, model.ErrNotFound) {
			writeError(w, http.StatusNotFound, "endpoint not found")
			return
		}
		if strings.Contains(err.Error(), "already exists") {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		s.writeStoreError(w, err)
		return
	}
	if ep, eerr := s.deps.Store.GetLLMEndpointForOwner(r.Context(), u.ID, created.EndpointID); eerr == nil {
		if cached, ok := s.consumeDraftModelTest(u.ID, ep.BaseURL, created.ModelID); ok {
			rawJSON := marshalBoundedModelTestJSON(cached)
			var testedTools *bool
			if !cached.Checks.Tools.Skipped {
				v := cached.Checks.Tools.OK
				testedTools = &v
			}
			var testedVision *bool
			if !cached.Checks.Vision.Skipped {
				v := cached.Checks.Vision.OK
				testedVision = &v
			}
			if uerr := s.deps.Store.UpdateLLMModelTestResult(r.Context(), created.ID, cached.Status, rawJSON, testedTools, testedVision, cached.TestedAt); uerr == nil {
				created.LastTestStatus = cached.Status
				created.LastTestJSON = rawJSON
				created.LastTestAt = cached.TestedAt
				if testedTools != nil {
					created.SupportsTools = *testedTools
				}
				if testedVision != nil {
					created.SupportsVision = *testedVision
				}
			}
		}
	}
	s.publishAccountLLMUpdated(u.ID)
	writeAccountLLMJSON(w, http.StatusCreated, created)
}

func (s *Server) handleUpdateLLMModel(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	existing, err := s.deps.Store.GetLLMModelForOwner(r.Context(), u.ID, id)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		s.writeStoreError(w, err)
		return
	}
	var req llmModelMutationRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// What is as it was found is not named, as in botChange: the page sends it along.
	var change model.LLMModelChange
	if modelID := strings.TrimSpace(req.ModelID); modelID != "" {
		named(&change.ModelID, existing.ModelID, modelID)
	}
	if req.DisplayName != nil {
		named(&change.DisplayName, existing.DisplayName, strings.TrimSpace(*req.DisplayName))
	}
	if req.ContextWindow != nil {
		if *req.ContextWindow < 0 {
			writeError(w, http.StatusBadRequest, "context_window must be >= 0")
			return
		}
		named(&change.ContextWindow, existing.ContextWindow, *req.ContextWindow)
	}
	if req.MaxTokens != nil {
		if *req.MaxTokens < 0 {
			writeError(w, http.StatusBadRequest, "max_tokens must be >= 0")
			return
		}
		named(&change.MaxTokens, existing.MaxTokens, *req.MaxTokens)
	}
	if req.SupportsTools != nil {
		named(&change.SupportsTools, existing.SupportsTools, *req.SupportsTools)
	}
	if req.SupportsVision != nil {
		named(&change.SupportsVision, existing.SupportsVision, *req.SupportsVision)
	}
	if req.DefaultReasoningEffort != nil {
		effort, err := normalizeReasoningEffort(*req.DefaultReasoningEffort)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		named(&change.DefaultReasoningEffort, existing.DefaultReasoningEffort, effort)
	}
	if req.Enabled != nil {
		named(&change.Enabled, existing.Enabled, *req.Enabled)
	}

	before, updated, err := s.deps.Store.EditLLMModel(r.Context(), u.ID, existing.ID, func(model.LLMModel) (model.LLMModelChange, error) {
		return change, nil
	})
	if err != nil {
		if strings.Contains(err.Error(), "already exists") {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		s.writeStoreError(w, err)
		return
	}
	if s.deps.LLMRouter != nil && (updated.Enabled != before.Enabled || updated.SupportsTools != before.SupportsTools) {
		s.deps.LLMRouter.NotifyModelGrantsChanged(updated.ID)
	}
	if updated.Enabled != before.Enabled {
		grantees, _ := s.deps.Store.ListLLMGranteeUserIDsForModel(r.Context(), updated.ID)
		s.publishAccountLLMUpdated(append([]string{u.ID}, grantees...)...)
	} else {
		s.publishAccountLLMUpdated(u.ID)
	}
	writeAccountLLMJSON(w, http.StatusOK, updated)
}

func (s *Server) handleDeleteLLMModel(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	resetBots := r.URL.Query().Get("reset_bots") == "1" || strings.EqualFold(r.URL.Query().Get("reset_bots"), "true")
	// Snapshot live grantees before deletion cascades user_llm_grants.
	grantees, _ := s.deps.Store.ListLLMGranteeUserIDsForModel(r.Context(), id)
	if err := s.deps.Store.DeleteLLMModel(r.Context(), u.ID, id, resetBots); err != nil {
		if errors.Is(err, model.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		s.writeStoreError(w, err)
		return
	}
	if s.deps.LLMRouter != nil {
		s.deps.LLMRouter.NotifyModelGrantsChanged(id)
	}
	s.publishAccountLLMUpdated(append([]string{u.ID}, grantees...)...)
	writeAccountLLMJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleGetLLMModelUsage(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if _, err := s.deps.Store.GetLLMModelForOwner(r.Context(), u.ID, id); err != nil {
		if errors.Is(err, model.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		s.writeStoreError(w, err)
		return
	}
	bots, err := s.deps.Store.ListBotsUsingLLMModel(r.Context(), u.ID, id)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	grants := []model.LLMModelGrantInfo{}
	if u.IsAdmin() {
		if g, _ := s.deps.Store.ListLLMGrantsForModel(r.Context(), u.ID, id); g != nil {
			grants = g
		}
	}
	writeAccountLLMJSON(w, http.StatusOK, map[string]any{"bots": bots, "grants": grants})
}

// --- Stage 3: Admin Model Sharing & Revocation ------------------------------

type llmGrantableUserView struct {
	ID          string `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role"`
}

func (s *Server) requireAdminModelOwner(w http.ResponseWriter, r *http.Request, modelID string) (model.User, model.LLMModel, model.LLMEndpoint, bool) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return model.User{}, model.LLMModel{}, model.LLMEndpoint{}, false
	}
	if !u.IsAdmin() {
		writeError(w, http.StatusForbidden, "only administrators can share LLM models")
		return model.User{}, model.LLMModel{}, model.LLMEndpoint{}, false
	}
	m, err := s.deps.Store.GetLLMModelForOwner(r.Context(), u.ID, strings.TrimSpace(modelID))
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return model.User{}, model.LLMModel{}, model.LLMEndpoint{}, false
		}
		s.writeStoreError(w, err)
		return model.User{}, model.LLMModel{}, model.LLMEndpoint{}, false
	}
	ep, err := s.deps.Store.GetLLMEndpointForOwner(r.Context(), u.ID, m.EndpointID)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return model.User{}, model.LLMModel{}, model.LLMEndpoint{}, false
		}
		s.writeStoreError(w, err)
		return model.User{}, model.LLMModel{}, model.LLMEndpoint{}, false
	}
	return u, m, ep, true
}

func (s *Server) handleListLLMModelGrants(w http.ResponseWriter, r *http.Request) {
	u, m, _, ok := s.requireAdminModelOwner(w, r, r.PathValue("id"))
	if !ok {
		return
	}
	grants, err := s.deps.Store.ListLLMGrantsForModel(r.Context(), u.ID, m.ID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	users, err := s.deps.Store.ListUsers(r.Context())
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	grantable := make([]llmGrantableUserView, 0, len(users))
	for _, cand := range users {
		if cand.ID == u.ID || cand.Disabled {
			continue
		}
		grantable = append(grantable, llmGrantableUserView{
			ID:          cand.ID,
			Username:    cand.Username,
			DisplayName: cand.DisplayName,
			Role:        cand.Role,
		})
	}
	now := time.Now().UTC()
	for i := range grants {
		if grants[i].TokenLimit > 0 {
			grants[i].PeriodUsedTokens, grants[i].PeriodResetAt = s.enrichGrantBudgetSpend(
				r.Context(), grants[i].GranteeUserID, grants[i].LLMModelID, grants[i].TokenLimit, grants[i].BudgetPeriod, now,
			)
		}
	}
	writeAccountLLMJSON(w, http.StatusOK, map[string]any{
		"model_id":   m.ID,
		"model_name": m.DisplayName,
		"grants":     grants,
		"users":      grantable,
	})
}

func (s *Server) handleCreateLLMModelGrant(w http.ResponseWriter, r *http.Request) {
	u, m, ep, ok := s.requireAdminModelOwner(w, r, r.PathValue("id"))
	if !ok {
		return
	}
	if !m.Enabled || !ep.Enabled {
		writeError(w, http.StatusBadRequest, "cannot share a disabled model or endpoint")
		return
	}
	var req struct {
		UserID          string  `json:"user_id"`
		AllCurrentUsers bool    `json:"all_current_users"`
		SetDefault      bool    `json:"set_default_if_unset"`
		TokenLimit      *int64  `json:"token_limit,omitempty"`
		BudgetPeriod    *string `json:"budget_period,omitempty"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	hasBudget := req.TokenLimit != nil || req.BudgetPeriod != nil
	var normLimit int64
	var normPeriod string
	if hasBudget {
		var rawLimit int64
		var rawPeriod string
		if req.TokenLimit != nil {
			rawLimit = *req.TokenLimit
		}
		if req.BudgetPeriod != nil {
			rawPeriod = *req.BudgetPeriod
		}
		var verr error
		normLimit, normPeriod, verr = model.ValidateGrantBudget(rawLimit, rawPeriod)
		if verr != nil {
			writeError(w, http.StatusBadRequest, verr.Error())
			return
		}
	}
	newlyGranted := []string{}
	budgetTargets := []string{}
	defaultTargets := []string{}
	if req.AllCurrentUsers {
		ids, err := s.deps.Store.GrantLLMModelToAllActiveUsers(r.Context(), u.ID, m.ID)
		if err != nil {
			s.writeStoreError(w, err)
			return
		}
		newlyGranted = append(newlyGranted, ids...)
		budgetTargets = append(budgetTargets, ids...)
		if req.SetDefault {
			if users, uerr := s.deps.Store.ListUsers(r.Context()); uerr == nil {
				defaultTargets = make([]string, 0, len(users))
				for _, cand := range users {
					if cand.ID == u.ID || cand.Disabled {
						continue
					}
					defaultTargets = append(defaultTargets, cand.ID)
				}
			}
		}
	} else {
		targetID := strings.TrimSpace(req.UserID)
		if targetID == "" {
			writeError(w, http.StatusBadRequest, "user_id or all_current_users is required")
			return
		}
		if targetID == u.ID {
			writeError(w, http.StatusBadRequest, "you already own this model")
			return
		}
		target, err := s.deps.Store.GetUser(r.Context(), targetID)
		if err != nil {
			if errors.Is(err, model.ErrNotFound) {
				writeError(w, http.StatusNotFound, "user not found")
				return
			}
			s.writeStoreError(w, err)
			return
		}
		if target.Disabled {
			writeError(w, http.StatusBadRequest, "cannot share a model with a disabled user")
			return
		}
		alreadyGranted := false
		if existing, gerr := s.deps.Store.ListLLMGrantsForGrantee(r.Context(), target.ID); gerr == nil {
			for _, g := range existing {
				if g.LLMModelID == m.ID {
					alreadyGranted = true
					break
				}
			}
		}
		if _, err := s.deps.Store.GrantLLMModel(r.Context(), target.ID, u.ID, m.ID); err != nil {
			s.writeStoreError(w, err)
			return
		}
		if !alreadyGranted {
			newlyGranted = append(newlyGranted, target.ID)
		}
		budgetTargets = []string{target.ID}
		if req.SetDefault {
			defaultTargets = []string{target.ID}
		}
	}
	if hasBudget {
		for _, uid := range budgetTargets {
			if _, err := s.deps.Store.UpdateLLMGrantBudget(r.Context(), u.ID, m.ID, uid, normLimit, normPeriod); err != nil {
				s.writeStoreError(w, err)
				return
			}
			if s.deps.LLMRouter != nil {
				s.deps.LLMRouter.NotifyGrantChanged(uid, m.ID)
			}
			s.resumeBudgetPausedForGrant(r.Context(), uid, m.ID)
		}
	}
	notifyIDs := make([]string, 0, 1+len(newlyGranted)+len(budgetTargets)+len(defaultTargets))
	notifyIDs = append(notifyIDs, u.ID)
	notifyIDs = append(notifyIDs, newlyGranted...)
	notifyIDs = append(notifyIDs, budgetTargets...)
	defaultsSet := 0
	if req.SetDefault {
		for _, uid := range defaultTargets {
			if sum := s.accountLLMSummary(r.Context(), uid); !sum.Ready {
				if serr := s.deps.Store.SetUserDefaultLLMModel(r.Context(), uid, m.ID); serr == nil {
					defaultsSet++
					notifyIDs = append(notifyIDs, uid)
				}
			}
		}
	}
	s.publishAccountLLMUpdated(notifyIDs...)
	grants, err := s.deps.Store.ListLLMGrantsForModel(r.Context(), u.ID, m.ID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	now := time.Now().UTC()
	for i := range grants {
		if grants[i].TokenLimit > 0 {
			grants[i].PeriodUsedTokens, grants[i].PeriodResetAt = s.enrichGrantBudgetSpend(
				r.Context(), grants[i].GranteeUserID, grants[i].LLMModelID, grants[i].TokenLimit, grants[i].BudgetPeriod, now,
			)
		}
	}
	writeAccountLLMJSON(w, http.StatusCreated, map[string]any{
		"granted_count": len(newlyGranted),
		"defaults_set":  defaultsSet,
		"grants":        grants,
	})
}

func (s *Server) handleUpdateLLMModelGrantBudget(w http.ResponseWriter, r *http.Request) {
	u, m, _, ok := s.requireAdminModelOwner(w, r, r.PathValue("id"))
	if !ok {
		return
	}
	granteeID := strings.TrimSpace(r.PathValue("userID"))
	if granteeID == "" {
		writeError(w, http.StatusBadRequest, "user id is required")
		return
	}
	var req struct {
		TokenLimit   int64  `json:"token_limit"`
		BudgetPeriod string `json:"budget_period"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	normLimit, normPeriod, verr := model.ValidateGrantBudget(req.TokenLimit, req.BudgetPeriod)
	if verr != nil {
		writeError(w, http.StatusBadRequest, verr.Error())
		return
	}
	updated, err := s.deps.Store.UpdateLLMGrantBudget(r.Context(), u.ID, m.ID, granteeID, normLimit, normPeriod)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			writeError(w, http.StatusNotFound, "grant not found")
			return
		}
		s.writeStoreError(w, err)
		return
	}
	if s.deps.LLMRouter != nil {
		s.deps.LLMRouter.NotifyGrantChanged(granteeID, m.ID)
	}
	s.resumeBudgetPausedForGrant(r.Context(), granteeID, m.ID)
	s.publishAccountLLMUpdated(u.ID, granteeID)
	grants, err := s.deps.Store.ListLLMGrantsForModel(r.Context(), u.ID, m.ID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	now := time.Now().UTC()
	for i := range grants {
		if grants[i].TokenLimit > 0 {
			grants[i].PeriodUsedTokens, grants[i].PeriodResetAt = s.enrichGrantBudgetSpend(
				r.Context(), grants[i].GranteeUserID, grants[i].LLMModelID, grants[i].TokenLimit, grants[i].BudgetPeriod, now,
			)
		}
	}
	writeAccountLLMJSON(w, http.StatusOK, map[string]any{
		"grant":  updated,
		"grants": grants,
	})
}

func (s *Server) handleDeleteLLMModelGrant(w http.ResponseWriter, r *http.Request) {
	u, m, _, ok := s.requireAdminModelOwner(w, r, r.PathValue("id"))
	if !ok {
		return
	}
	granteeID := strings.TrimSpace(r.PathValue("userID"))
	if granteeID == "" {
		writeError(w, http.StatusBadRequest, "user id is required")
		return
	}
	if err := s.deps.Store.RevokeLLMModelGrant(r.Context(), u.ID, m.ID, granteeID); err != nil {
		if errors.Is(err, model.ErrNotFound) {
			writeError(w, http.StatusNotFound, "grant not found")
			return
		}
		s.writeStoreError(w, err)
		return
	}
	if s.deps.LLMRouter != nil {
		s.deps.LLMRouter.NotifyGrantChanged(granteeID, m.ID)
	}
	s.resumeBudgetPausedForGrant(r.Context(), granteeID, m.ID)
	s.publishAccountLLMUpdated(u.ID, granteeID)
	writeAccountLLMJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminListUserLLMGrants(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	targetID := strings.TrimSpace(r.PathValue("id"))
	target, err := s.deps.Store.GetUser(r.Context(), targetID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	grants, err := s.deps.Store.ListLLMGrantsByGrantor(r.Context(), target.ID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeAccountLLMJSON(w, http.StatusOK, map[string]any{
		"user_id":         target.ID,
		"username":        target.Username,
		"is_active_admin": target.IsAdmin(),
		"grants":          grants,
	})
}

func (s *Server) handleAdminRevokeUserLLMGrant(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	targetID := strings.TrimSpace(r.PathValue("id"))
	grantID := strings.TrimSpace(r.PathValue("grantID"))
	if targetID == "" || grantID == "" {
		writeError(w, http.StatusBadRequest, "user id and grant id are required")
		return
	}
	granteeID, err := s.deps.Store.RevokeLLMGrantByID(r.Context(), targetID, grantID)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			writeError(w, http.StatusNotFound, "grant not found")
			return
		}
		s.writeStoreError(w, err)
		return
	}
	if s.deps.LLMRouter != nil {
		s.deps.LLMRouter.NotifyModelGrantsChanged("")
	}
	s.resumeBudgetPausedForUser(r.Context(), granteeID)
	s.publishAccountLLMUpdated(targetID, granteeID)
	writeAccountLLMJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// resolveLiveInviteModel checks whether modelID is currently owned by an active
// admin grantorID and both the model and its parent endpoint are enabled.
func (s *Server) resolveLiveInviteModel(ctx context.Context, grantorID, modelID string) (model.LLMModel, model.LLMEndpoint, bool) {
	grantorID = strings.TrimSpace(grantorID)
	modelID = strings.TrimSpace(modelID)
	if grantorID == "" || modelID == "" || s.deps.Store == nil {
		return model.LLMModel{}, model.LLMEndpoint{}, false
	}
	grantor, err := s.deps.Store.GetUser(ctx, grantorID)
	if err != nil || grantor.Disabled || !grantor.IsAdmin() {
		return model.LLMModel{}, model.LLMEndpoint{}, false
	}
	m, err := s.deps.Store.GetLLMModelForOwner(ctx, grantor.ID, modelID)
	if err != nil || !m.Enabled {
		return model.LLMModel{}, model.LLMEndpoint{}, false
	}
	ep, err := s.deps.Store.GetLLMEndpointForOwner(ctx, grantor.ID, m.EndpointID)
	if err != nil || !ep.Enabled {
		return model.LLMModel{}, model.LLMEndpoint{}, false
	}
	return m, ep, true
}

func (s *Server) inviteModelDisplayName(ctx context.Context, grantorID, modelID string) string {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" || s.deps.Store == nil {
		return ""
	}
	if m, _, ok := s.resolveLiveInviteModel(ctx, grantorID, modelID); ok {
		if m.DisplayName != "" {
			return m.DisplayName
		}
		return m.ModelID
	}
	if m, err := s.deps.Store.GetLLMModelForOwner(ctx, strings.TrimSpace(grantorID), modelID); err == nil {
		name := m.DisplayName
		if name == "" {
			name = m.ModelID
		}
		return name + " (unavailable)"
	}
	return "(deleted model)"
}

// applyInviteLLMGrants grants any live invited default / vision model referenced
// by tok to the newly registered userID. If the inviting admin is disabled or a
// referenced model/endpoint is gone or disabled, it skips gracefully so
// registration still succeeds and the invitee lands in normal onboarding.
func (s *Server) applyInviteLLMGrants(ctx context.Context, tok model.AuthBootstrapToken, userID string) {
	if tok.Purpose != "invite" || s.deps.Store == nil {
		return
	}
	grantorID := strings.TrimSpace(tok.InvitedBy)
	chatID := strings.TrimSpace(tok.GrantedLLMModelID)
	visID := strings.TrimSpace(tok.GrantedVisionLLMModelID)
	if chatID == "" && visID == "" {
		return
	}
	grantedAny := false
	if chatID != "" {
		if applied, err := s.deps.Store.ApplyInviteLLMGrantIfLive(ctx, userID, grantorID, chatID, "chat"); err != nil {
			log.Printf("ratchet [WARN] invite %s: failed applying default model %s for user %s: %v", tok.ID, chatID, userID, err)
		} else if applied {
			grantedAny = true
		} else {
			log.Printf("ratchet [INFO] invite %s: granted default model %s unavailable at acceptance; invitee %s will onboard normally", tok.ID, chatID, userID)
		}
	}
	if visID != "" {
		if applied, err := s.deps.Store.ApplyInviteLLMGrantIfLive(ctx, userID, grantorID, visID, "vision"); err != nil {
			log.Printf("ratchet [WARN] invite %s: failed applying vision model %s for user %s: %v", tok.ID, visID, userID, err)
		} else if applied {
			grantedAny = true
		} else {
			log.Printf("ratchet [INFO] invite %s: granted vision model %s unavailable at acceptance; skipped", tok.ID, visID)
		}
	}
	if grantedAny {
		s.publishAccountLLMUpdated(grantorID, userID)
	}
}

func (s *Server) handleTestLLMModel(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	release, ok := s.requireLLMProbeQuota(w, u.ID)
	if !ok {
		return
	}
	defer release()
	id := strings.TrimSpace(r.PathValue("id"))
	// Owner-only: grantees may never probe, inspect errors from, or mutate the
	// grantor's model/endpoint rows.
	m, err := s.deps.Store.GetLLMModelForOwner(r.Context(), u.ID, id)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		s.writeStoreError(w, err)
		return
	}
	ep, err := s.deps.Store.GetLLMEndpointForOwner(r.Context(), u.ID, m.EndpointID)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		s.writeStoreError(w, err)
		return
	}
	var req struct {
		IncludeVision bool `json:"include_vision"`
	}
	if r.ContentLength != 0 {
		if derr := decodeJSON(r, &req); derr != nil {
			writeError(w, http.StatusBadRequest, derr.Error())
			return
		}
	}
	apiKey, headers, err := s.openEndpointSecrets(ep)
	if err != nil {
		writeSecretsOrStoreError(w, err)
		return
	}
	res := llm.TestModel(r.Context(), llm.ProbeEndpointConfig{
		APIType:         ep.APIType,
		BaseURL:         ep.BaseURL,
		APIKey:          apiKey,
		Headers:         headers,
		Policy:          s.urlPolicyForUser(u),
		ReasoningEffort: m.DefaultReasoningEffort,
	}, m.ModelID, req.IncludeVision)

	rawJSON := marshalBoundedModelTestJSON(res)
	var supportsTools *bool
	if !res.Checks.Tools.Skipped {
		v := res.Checks.Tools.OK
		supportsTools = &v
	}
	var supportsVision *bool
	if !res.Checks.Vision.Skipped {
		v := res.Checks.Vision.OK
		supportsVision = &v
	}
	_ = s.deps.Store.UpdateLLMModelTestResult(r.Context(), m.ID, res.Status, rawJSON, supportsTools, supportsVision, res.TestedAt)
	s.publishAccountLLMUpdated(u.ID)
	writeAccountLLMJSON(w, http.StatusOK, res)
}
