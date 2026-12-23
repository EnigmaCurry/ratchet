package server

import (
	"context"
	"errors"
	"net/http"
	"sort"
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
					if acc.TokenLimit > 0 {
						view.TokenLimit = acc.TokenLimit
						view.BudgetPeriod = acc.BudgetPeriod
						view.PeriodUsedTokens, view.PeriodResetAt = s.enrichGrantBudgetSpend(
							ctx, u.ID, acc.Model.ID, acc.TokenLimit, acc.BudgetPeriod, time.Now().UTC(),
						)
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

// handleGetAccountSharedLLMUsage returns grantee token usage against models
// owned by the authenticated caller, grouped per model and per grantee and
// split strictly by purpose. It intentionally never exposes bot IDs, bot names,
// task IDs, or Pod names of grantees.
func (s *Server) handleGetAccountSharedLLMUsage(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	if s.llmUsageRateLimit != nil && !s.llmUsageRateLimit.allowAndRecord("user:"+u.ID) {
		writeError(w, http.StatusTooManyRequests, "too many usage requests; try again shortly")
		return
	}
	now := time.Now().UTC()
	q := r.URL.Query()
	normRange, fromDay, toDay, valid := model.ResolveUsageDateRange(
		q.Get("range"),
		q.Get("from"),
		q.Get("to"),
		now,
	)
	if !valid {
		writeError(w, http.StatusBadRequest, "invalid usage date range (use range=today|7d|30d|month|all or YYYY-MM-DD from/to)")
		return
	}
	modelFilter := strings.TrimSpace(q.Get("model_id"))
	granteeFilter := strings.TrimSpace(q.Get("grantee_user_id"))

	timeout := s.llmUsageQueryTimeout
	if timeout <= 0 {
		timeout = defaultLLMUsageQueryTimeout
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	raw, err := s.deps.Store.QueryOwnerSharedLLMUsage(ctx, model.OwnerSharedLLMUsageQuery{
		OwnerUserID:   u.ID,
		FromDay:       fromDay,
		ToDay:         toDay,
		LLMModelID:    modelFilter,
		GranteeUserID: granteeFilter,
	})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			writeError(w, http.StatusServiceUnavailable, "usage query timed out; try a narrower date range")
			return
		}
		s.writeStoreError(w, err)
		return
	}

	// Build active grant lookup (modelID -> granteeID -> grant) for owner's live grants.
	activeGrants := map[string]map[string]model.AdminGrantorGrantInfo{}
	if gList, gerr := s.deps.Store.ListLLMGrantsByGrantor(ctx, u.ID); gerr == nil {
		for _, g := range gList {
			if activeGrants[g.LLMModelID] == nil {
				activeGrants[g.LLMModelID] = map[string]model.AdminGrantorGrantInfo{}
			}
			activeGrants[g.LLMModelID][g.GranteeUserID] = g
		}
	}

	type granteeBucket struct {
		totals    model.LLMUsageTotals
		byPurpose []model.LLMUsagePurposeRow
	}
	type modelBucket struct {
		totals   model.LLMUsageTotals
		grantees map[string]*granteeBucket
	}
	byModelMap := map[string]*modelBucket{}
	addTotals := func(dst *model.LLMUsageTotals, src model.LLMUsageTotals) {
		dst.Calls += src.Calls
		dst.EstimatedCalls += src.EstimatedCalls
		dst.PromptTokens += src.PromptTokens
		dst.CompletionTokens += src.CompletionTokens
		dst.TotalTokens += src.TotalTokens
		dst.DurationMS += src.DurationMS
		if src.CachedPromptTokens != nil && src.CachedReportedCalls > 0 {
			prev := int64(0)
			if dst.CachedPromptTokens != nil {
				prev = *dst.CachedPromptTokens
			}
			v := prev + *src.CachedPromptTokens
			dst.CachedPromptTokens = &v
			dst.CachedReportedCalls += src.CachedReportedCalls
		}
	}

	for _, row := range raw.Rows {
		mb := byModelMap[row.LLMModelID]
		if mb == nil {
			mb = &modelBucket{grantees: map[string]*granteeBucket{}}
			byModelMap[row.LLMModelID] = mb
		}
		addTotals(&mb.totals, row.LLMUsageTotals)
		gb := mb.grantees[row.GranteeUserID]
		if gb == nil {
			gb = &granteeBucket{}
			mb.grantees[row.GranteeUserID] = gb
		}
		addTotals(&gb.totals, row.LLMUsageTotals)
		gb.byPurpose = append(gb.byPurpose, model.LLMUsagePurposeRow{
			Purpose:        row.Purpose,
			LLMUsageTotals: row.LLMUsageTotals,
		})
	}

	userCache := map[string]*model.User{}
	byModel := make([]model.OwnerSharedLLMModelView, 0, len(byModelMap))
	for mid, mb := range byModelMap {
		mv := model.OwnerSharedLLMModelView{
			LLMModelID: mid,
			ModelLabel: "deleted model",
			Deleted:    true,
			Totals:     mb.totals,
			Grantees:   make([]model.OwnerSharedLLMGranteeView, 0, len(mb.grantees)),
		}
		if m, merr := s.deps.Store.GetLLMModelForOwner(ctx, u.ID, mid); merr == nil {
			mv.Deleted = false
			mv.ModelWireID = m.ModelID
			if lbl := strings.TrimSpace(m.DisplayName); lbl != "" {
				mv.ModelLabel = lbl
			} else {
				mv.ModelLabel = m.ModelID
			}
		}
		for gid, gb := range mb.grantees {
			sort.Slice(gb.byPurpose, func(i, j int) bool {
				if gb.byPurpose[i].TotalTokens != gb.byPurpose[j].TotalTokens {
					return gb.byPurpose[i].TotalTokens > gb.byPurpose[j].TotalTokens
				}
				return gb.byPurpose[i].Purpose < gb.byPurpose[j].Purpose
			})
			gv := model.OwnerSharedLLMGranteeView{
				GranteeUserID:   gid,
				GranteeUsername: "deleted user",
				GranteeDeleted:  true,
				Totals:          gb.totals,
				ByPurpose:       gb.byPurpose,
			}
			gu, cached := userCache[gid]
			if !cached {
				if fetched, uerr := s.deps.Store.GetUser(ctx, gid); uerr == nil {
					uc := fetched
					gu = &uc
				}
				userCache[gid] = gu
			}
			if gu != nil {
				gv.GranteeDeleted = false
				gv.GranteeUsername = gu.Username
				gv.GranteeDisplayName = gu.DisplayName
			}
			if gm, ok := activeGrants[mid]; ok {
				if ginfo, gok := gm[gid]; gok {
					gv.GrantActive = true
					gv.TokenLimit = ginfo.TokenLimit
					gv.BudgetPeriod = ginfo.BudgetPeriod
					if ginfo.TokenLimit > 0 {
						gv.PeriodUsedTokens, gv.PeriodResetAt = s.enrichGrantBudgetSpend(
							ctx, gid, mid, ginfo.TokenLimit, ginfo.BudgetPeriod, now,
						)
					}
				}
			}
			mv.Grantees = append(mv.Grantees, gv)
		}
		sort.Slice(mv.Grantees, func(i, j int) bool {
			if mv.Grantees[i].Totals.TotalTokens != mv.Grantees[j].Totals.TotalTokens {
				return mv.Grantees[i].Totals.TotalTokens > mv.Grantees[j].Totals.TotalTokens
			}
			return mv.Grantees[i].GranteeUsername < mv.Grantees[j].GranteeUsername
		})
		byModel = append(byModel, mv)
	}
	sort.Slice(byModel, func(i, j int) bool {
		if byModel[i].Totals.TotalTokens != byModel[j].Totals.TotalTokens {
			return byModel[i].Totals.TotalTokens > byModel[j].Totals.TotalTokens
		}
		return byModel[i].LLMModelID < byModel[j].LLMModelID
	})

	writeAccountLLMJSON(w, http.StatusOK, model.AccountSharedLLMUsageResponse{
		Range:     normRange,
		From:      fromDay,
		To:        toDay,
		Totals:    raw.Totals,
		ByModel:   byModel,
		ByPurpose: raw.ByPurpose,
		ByDay:     raw.ByDay,
	})
}
