package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

const (
	llmUsageRateLimitMax        = 30
	llmUsageRateLimitWindow     = time.Minute
	defaultLLMUsageQueryTimeout = 5 * time.Second
)

// SetLLMUsageQueryTimeout overrides the per-request query deadline for
// GET /api/account/llm/usage (intended for tests).
func (s *Server) SetLLMUsageQueryTimeout(d time.Duration) {
	s.llmUsageQueryTimeout = d
}

// handleGetAccountLLMUsage returns the authenticated caller's OWN token usage
// (as spender) aggregated across daily rollups and raw 30-day ledger events.
// Model and bot labels are resolved strictly at read time with tenant ACL and
// encrypted-Pod lock checks — display names are never stored in the ledger.
//
// This route (GET /api/account/llm/usage) is distinct from the existing
// delete-confirmation reference endpoints (/models/{id}/usage and
// /endpoints/{id}/usage).
func (s *Server) handleGetAccountLLMUsage(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	if s.llmUsageRateLimit != nil && !s.llmUsageRateLimit.allowAndRecord("user:"+u.ID) {
		writeError(w, http.StatusTooManyRequests, "too many usage requests; try again shortly")
		return
	}
	q := r.URL.Query()
	normRange, fromDay, toDay, valid := model.ResolveUsageDateRange(
		q.Get("range"),
		q.Get("from"),
		q.Get("to"),
		time.Now().UTC(),
	)
	if !valid {
		writeError(w, http.StatusBadRequest, "invalid usage date range (use range=today|7d|30d|month|all or YYYY-MM-DD from/to)")
		return
	}
	modelFilter := strings.TrimSpace(q.Get("model_id"))

	timeout := s.llmUsageQueryTimeout
	if timeout <= 0 {
		timeout = defaultLLMUsageQueryTimeout
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	raw, err := s.deps.Store.QueryUserLLMUsage(ctx, model.LLMUsageQuery{
		SpenderUserID: u.ID,
		FromDay:       fromDay,
		ToDay:         toDay,
		LLMModelID:    modelFilter,
	})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			writeError(w, http.StatusServiceUnavailable, "usage query timed out; try a narrower date range")
			return
		}
		s.writeStoreError(w, err)
		return
	}

	byModel := make([]model.AccountLLMUsageModelView, 0, len(raw.ByModel))
	for _, row := range raw.ByModel {
		view := model.AccountLLMUsageModelView{
			LLMModelID:     row.LLMModelID,
			ModelLabel:     "deleted model",
			Shared:         row.EndpointOwnerUserID != "" && row.EndpointOwnerUserID != u.ID,
			Deleted:        true,
			LLMUsageTotals: row.LLMUsageTotals,
		}
		if acc, aerr := s.deps.Store.GetAccessibleLLMModel(ctx, u.ID, row.LLMModelID); aerr == nil && acc != nil {
			if acc.Granted && (!acc.Model.Enabled || !acc.Endpoint.Enabled) {
				// Granted model or its endpoint is disabled by its owner: hide
				// live metadata just like /api/account/llm and revoked shares.
				view.Deleted = false
				view.Unavailable = true
				view.Shared = false
				view.ModelLabel = "unavailable model"
			} else {
				view.Deleted = false
				view.ModelWireID = acc.Model.ModelID
				if lbl := strings.TrimSpace(acc.Model.DisplayName); lbl != "" {
					view.ModelLabel = lbl
				} else {
					view.ModelLabel = acc.Model.ModelID
				}
				view.Shared = acc.Granted
				if acc.Granted {
					if acc.GrantorUsername != "" {
						view.SharedBy = "@" + acc.GrantorUsername
					} else if acc.GrantorDisplayName != "" {
						view.SharedBy = acc.GrantorDisplayName
					}
				}
			}
		} else if _, merr := s.deps.Store.GetLLMModel(ctx, row.LLMModelID); merr == nil {
			// Model row still exists but the caller can no longer access it
			// (e.g. revoked share or dormant grant). Never reveal its name,
			// wire model ID, shared status, or grantor.
			view.Deleted = false
			view.Unavailable = true
			view.Shared = false
			view.ModelLabel = "unavailable model"
		}
		byModel = append(byModel, view)
	}

	podCache := map[string]*model.Pod{}
	podAccessCache := map[string]bool{}
	byBot := make([]model.AccountLLMUsageBotView, 0, len(raw.ByBot))
	for _, row := range raw.ByBot {
		view := model.AccountLLMUsageBotView{
			BotID:          row.BotID,
			BotName:        "deleted bot",
			Deleted:        true,
			LLMUsageTotals: row.LLMUsageTotals,
		}
		if row.BotID == "" {
			view.BotName = "unattributed"
			view.Deleted = false
			byBot = append(byBot, view)
			continue
		}
		bot, berr := s.deps.Store.GetBot(ctx, row.BotID)
		if berr != nil {
			byBot = append(byBot, view)
			continue
		}
		pod, cached := podCache[bot.PodID]
		if !cached {
			if p, perr := s.deps.Store.GetPod(ctx, bot.PodID); perr == nil {
				pCopy := p
				pod = &pCopy
			}
			podCache[bot.PodID] = pod
		}
		if pod == nil {
			byBot = append(byBot, view)
			continue
		}
		allowed, checked := podAccessCache[pod.ID]
		if !checked {
			okAccess, aerr := s.deps.Store.CheckPodAccess(ctx, u.ID, pod.ID, model.PodRoleViewer)
			allowed = aerr == nil && okAccess
			podAccessCache[pod.ID] = allowed
		}
		if !allowed {
			byBot = append(byBot, view)
			continue
		}
		view.Deleted = false
		if s.isPodLocked(*pod) {
			view.EncryptedLocked = true
			view.BotName = "encrypted bot (locked)"
			byBot = append(byBot, view)
			continue
		}
		if name := strings.TrimSpace(bot.DisplayName); name != "" {
			view.BotName = name
		} else {
			view.BotName = bot.Name
		}
		view.PodID = pod.ID
		view.PodSlug = pod.Slug
		if pn := strings.TrimSpace(pod.DisplayName); pn != "" {
			view.PodName = pn
		} else {
			view.PodName = pod.Slug
		}
		byBot = append(byBot, view)
	}

	writeAccountLLMJSON(w, http.StatusOK, model.AccountLLMUsageResponse{
		Range:     normRange,
		From:      fromDay,
		To:        toDay,
		Totals:    raw.Totals,
		ByModel:   byModel,
		ByBot:     byBot,
		ByPurpose: raw.ByPurpose,
		ByDay:     raw.ByDay,
	})
}
