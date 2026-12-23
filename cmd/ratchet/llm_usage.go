package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

func runLLMUsage(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("llm usage", flag.ContinueOnError)
	userFlag := fs.String("user", "", "User ID or username (default: first active admin or dev user)")
	rangeFlag := fs.String("range", "30d", "Date range: today, 7d, 30d, month, all")
	fromFlag := fs.String("from", "", "Inclusive UTC start date (YYYY-MM-DD)")
	toFlag := fs.String("to", "", "Inclusive UTC end date (YYYY-MM-DD)")
	modelFlag := fs.String("model", "", "Optional model row ID, model_id, or display name filter")
	sharedFlag := fs.Bool("shared", false, "Show usage by grantees of models owned by this user (owner view; never shows bot names)")
	granteeFlag := fs.String("grantee", "", "Optional grantee username or user ID filter (with --shared)")
	asJSON := fs.Bool("json", false, "Emit JSON output")
	fs.SetOutput(errOut)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(errOut, "ratchet llm usage: unexpected argument(s): %s\n", strings.Join(fs.Args(), " "))
		return 2
	}

	now := time.Now().UTC()
	normRange, fromDay, toDay, valid := model.ResolveUsageDateRange(*rangeFlag, *fromFlag, *toFlag, now)
	if !valid {
		fmt.Fprintln(errOut, "ratchet llm usage: invalid --range or --from/--to (use today|7d|30d|month|all or YYYY-MM-DD)")
		return 2
	}

	cfg := config.FromEnv()
	ctx := context.Background()
	st, _, err := openLLMCLIStoreAndSealer(cfg)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm usage: %v\n", err)
		return 1
	}
	defer st.Close()

	u, err := resolveLLMCLIUser(ctx, st, cfg, *userFlag, false)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm usage: %v\n", err)
		return 1
	}

	if *sharedFlag {
		return runLLMSharedUsage(ctx, st, u, normRange, fromDay, toDay, *modelFlag, *granteeFlag, *asJSON, now, out, errOut)
	}

	modelFilter := strings.TrimSpace(*modelFlag)
	if modelFilter != "" {
		if acc, aerr := resolveAccessibleModelByRef(ctx, st, u.ID, modelFilter); aerr == nil && acc != nil {
			if !(acc.Granted && (!acc.Model.Enabled || !acc.Endpoint.Enabled)) {
				modelFilter = acc.Model.ID
			}
		}
		// Otherwise keep raw modelFilter so users can query historical deleted model IDs.
	}

	raw, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{
		SpenderUserID: u.ID,
		FromDay:       fromDay,
		ToDay:         toDay,
		LLMModelID:    modelFilter,
	})
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm usage: %v\n", err)
		return 1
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
		if acc, aerr := st.GetAccessibleLLMModel(ctx, u.ID, row.LLMModelID); aerr == nil && acc != nil {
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
						if _, bFrom, bTo, bReset, ok := model.BudgetPeriodWindow(acc.BudgetPeriod, now); ok {
							view.PeriodResetAt = bReset
							if used, uerr := st.QueryGrantPeriodSpend(ctx, u.ID, acc.Model.ID, bFrom, bTo); uerr == nil {
								view.PeriodUsedTokens = used
							}
						}
					}
				}
			}
		} else if _, merr := st.GetLLMModel(ctx, row.LLMModelID); merr == nil {
			// Model row still exists but caller can no longer access it
			// (e.g. revoked share or dormant grant). Never reveal its name,
			// wire model ID, shared status, or grantor.
			view.Deleted = false
			view.Unavailable = true
			view.Shared = false
			view.ModelLabel = "unavailable model"
		}
		byModel = append(byModel, view)
	}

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
		bot, berr := st.GetBot(ctx, row.BotID)
		if berr != nil {
			byBot = append(byBot, view)
			continue
		}
		pod, perr := st.GetPod(ctx, bot.PodID)
		if perr != nil {
			byBot = append(byBot, view)
			continue
		}
		allowed, aerr := st.CheckPodAccess(ctx, u.ID, pod.ID, model.PodRoleViewer)
		if aerr != nil || !allowed {
			byBot = append(byBot, view)
			continue
		}
		view.Deleted = false
		if pod.Encrypted {
			// CLI runs without an unlocked Vault keyring; redact encrypted Pod names.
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

	resp := model.AccountLLMUsageResponse{
		Range:     normRange,
		From:      fromDay,
		To:        toDay,
		Totals:    raw.Totals,
		ByModel:   byModel,
		ByBot:     byBot,
		ByPurpose: raw.ByPurpose,
		ByDay:     raw.ByDay,
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		_ = enc.Encode(resp)
		return 0
	}

	rangeDesc := normRange
	if fromDay != "" && toDay != "" {
		rangeDesc = fmt.Sprintf("%s (%s .. %s UTC)", normRange, fromDay, toDay)
	} else if fromDay != "" {
		rangeDesc = fmt.Sprintf("%s (from %s UTC)", normRange, fromDay)
	} else if toDay != "" {
		rangeDesc = fmt.Sprintf("%s (through %s UTC)", normRange, toDay)
	}
	fmt.Fprintf(out, "Token usage for %s (%s) — %s\n", u.Username, u.ID, rangeDesc)
	fmt.Fprintf(out, "Total: %s tokens (prompt %s, completion %s, cached %s) across %d call(s)%s, duration %s\n",
		formatCLITokens(resp.Totals.TotalTokens, resp.Totals.EstimatedCalls > 0),
		formatCLITokens(resp.Totals.PromptTokens, false),
		formatCLITokens(resp.Totals.CompletionTokens, false),
		formatCLICached(resp.Totals.CachedPromptTokens),
		resp.Totals.Calls,
		formatCLIEstSuffix(resp.Totals.EstimatedCalls),
		formatCLIDuration(resp.Totals.DurationMS),
	)

	if len(resp.ByModel) > 0 {
		fmt.Fprintln(out, "\nBy Model:")
		tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "  MODEL\tCALLS\tPROMPT\tCOMPLETION\tCACHED\tTOTAL\tBUDGET\tDURATION")
		for _, m := range resp.ByModel {
			lbl := m.ModelLabel
			if m.Shared && m.SharedBy != "" {
				lbl += " (" + m.SharedBy + ")"
			}
			budgetCol := "-"
			if m.TokenLimit > 0 {
				budgetCol = fmt.Sprintf("%d/%d (%s)", m.PeriodUsedTokens, m.TokenLimit, m.BudgetPeriod)
			}
			fmt.Fprintf(tw, "  %s\t%d%s\t%d\t%d\t%s\t%s\t%s\t%s\n",
				lbl, m.Calls, formatCLIEstSuffix(m.EstimatedCalls),
				m.PromptTokens, m.CompletionTokens,
				formatCLICached(m.CachedPromptTokens),
				formatCLITokens(m.TotalTokens, m.EstimatedCalls > 0),
				budgetCol,
				formatCLIDuration(m.DurationMS),
			)
		}
		_ = tw.Flush()
	}

	if len(resp.ByBot) > 0 {
		fmt.Fprintln(out, "\nBy Bot:")
		tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "  BOT\tCALLS\tPROMPT\tCOMPLETION\tCACHED\tTOTAL\tDURATION")
		for _, b := range resp.ByBot {
			lbl := b.BotName
			if b.PodSlug != "" {
				lbl = b.PodSlug + "/" + lbl
			}
			fmt.Fprintf(tw, "  %s\t%d%s\t%d\t%d\t%s\t%s\t%s\n",
				lbl, b.Calls, formatCLIEstSuffix(b.EstimatedCalls),
				b.PromptTokens, b.CompletionTokens,
				formatCLICached(b.CachedPromptTokens),
				formatCLITokens(b.TotalTokens, b.EstimatedCalls > 0),
				formatCLIDuration(b.DurationMS),
			)
		}
		_ = tw.Flush()
	}

	if len(resp.ByPurpose) > 0 {
		fmt.Fprintln(out, "\nBy Purpose:")
		tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "  PURPOSE\tCALLS\tPROMPT\tCOMPLETION\tCACHED\tTOTAL\tDURATION")
		for _, p := range resp.ByPurpose {
			fmt.Fprintf(tw, "  %s\t%d%s\t%d\t%d\t%s\t%s\t%s\n",
				p.Purpose, p.Calls, formatCLIEstSuffix(p.EstimatedCalls),
				p.PromptTokens, p.CompletionTokens,
				formatCLICached(p.CachedPromptTokens),
				formatCLITokens(p.TotalTokens, p.EstimatedCalls > 0),
				formatCLIDuration(p.DurationMS),
			)
		}
		_ = tw.Flush()
	}

	if len(resp.ByDay) > 0 {
		fmt.Fprintln(out, "\nBy Day (UTC):")
		tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "  DAY\tCALLS\tPROMPT\tCOMPLETION\tCACHED\tTOTAL\tDURATION")
		for _, d := range resp.ByDay {
			fmt.Fprintf(tw, "  %s\t%d%s\t%d\t%d\t%s\t%s\t%s\n",
				d.Day, d.Calls, formatCLIEstSuffix(d.EstimatedCalls),
				d.PromptTokens, d.CompletionTokens,
				formatCLICached(d.CachedPromptTokens),
				formatCLITokens(d.TotalTokens, d.EstimatedCalls > 0),
				formatCLIDuration(d.DurationMS),
			)
		}
		_ = tw.Flush()
	}
	return 0
}

func formatCLITokens(n int64, estimated bool) string {
	if estimated {
		return fmt.Sprintf("~%d", n)
	}
	return fmt.Sprintf("%d", n)
}

func formatCLICached(p *int64) string {
	if p == nil {
		return "-"
	}
	return fmt.Sprintf("%d", *p)
}

func formatCLIEstSuffix(est int64) string {
	if est <= 0 {
		return ""
	}
	return fmt.Sprintf(" (%d est.)", est)
}

func formatCLIDuration(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	return fmt.Sprintf("%.1fs", float64(ms)/1000.0)
}

func runLLMSharedUsage(
	ctx context.Context,
	st *store.SQLiteStore,
	owner model.User,
	normRange, fromDay, toDay, modelFlag, granteeFlag string,
	asJSON bool,
	now time.Time,
	out, errOut io.Writer,
) int {
	modelFilter := strings.TrimSpace(modelFlag)
	if modelFilter != "" {
		if m, _, merr := resolveOwnedModelByRef(ctx, st, owner.ID, modelFilter); merr == nil {
			modelFilter = m.ID
		}
	}
	granteeFilter := strings.TrimSpace(granteeFlag)
	if granteeFilter != "" {
		if gu, uerr := resolveCLIExistingUser(ctx, st, granteeFilter); uerr == nil {
			granteeFilter = gu.ID
		}
	}

	raw, err := st.QueryOwnerSharedLLMUsage(ctx, model.OwnerSharedLLMUsageQuery{
		OwnerUserID:   owner.ID,
		FromDay:       fromDay,
		ToDay:         toDay,
		LLMModelID:    modelFilter,
		GranteeUserID: granteeFilter,
	})
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm usage --shared: %v\n", err)
		return 1
	}

	activeGrants := map[string]map[string]model.AdminGrantorGrantInfo{}
	if gList, gerr := st.ListLLMGrantsByGrantor(ctx, owner.ID); gerr == nil {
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

	byModel := make([]model.OwnerSharedLLMModelView, 0, len(byModelMap))
	for mid, mb := range byModelMap {
		mv := model.OwnerSharedLLMModelView{
			LLMModelID: mid,
			ModelLabel: "deleted model",
			Deleted:    true,
			Totals:     mb.totals,
			Grantees:   make([]model.OwnerSharedLLMGranteeView, 0, len(mb.grantees)),
		}
		if m, merr := st.GetLLMModelForOwner(ctx, owner.ID, mid); merr == nil {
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
			if gu, uerr := st.GetUser(ctx, gid); uerr == nil {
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
						if _, bFrom, bTo, bReset, ok := model.BudgetPeriodWindow(ginfo.BudgetPeriod, now); ok {
							gv.PeriodResetAt = bReset
							if used, uerr := st.QueryGrantPeriodSpend(ctx, gid, mid, bFrom, bTo); uerr == nil {
								gv.PeriodUsedTokens = used
							}
						}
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

	resp := model.AccountSharedLLMUsageResponse{
		Range:     normRange,
		From:      fromDay,
		To:        toDay,
		Totals:    raw.Totals,
		ByModel:   byModel,
		ByPurpose: raw.ByPurpose,
		ByDay:     raw.ByDay,
	}
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		_ = enc.Encode(resp)
		return 0
	}

	rangeDesc := normRange
	if fromDay != "" && toDay != "" {
		rangeDesc = fmt.Sprintf("%s (%s .. %s UTC)", normRange, fromDay, toDay)
	} else if fromDay != "" {
		rangeDesc = fmt.Sprintf("%s (from %s UTC)", normRange, fromDay)
	} else if toDay != "" {
		rangeDesc = fmt.Sprintf("%s (through %s UTC)", normRange, toDay)
	}
	fmt.Fprintf(out, "Shared model usage for owner %s (%s) — %s\n", owner.Username, owner.ID, rangeDesc)
	fmt.Fprintf(out, "Total: %s tokens across %d call(s)%s, duration %s\n",
		formatCLITokens(resp.Totals.TotalTokens, resp.Totals.EstimatedCalls > 0),
		resp.Totals.Calls,
		formatCLIEstSuffix(resp.Totals.EstimatedCalls),
		formatCLIDuration(resp.Totals.DurationMS),
	)
	for _, m := range resp.ByModel {
		fmt.Fprintf(out, "\nModel: %s (%s) — %s tokens (%d calls)\n",
			m.ModelLabel, m.LLMModelID, formatCLITokens(m.Totals.TotalTokens, m.Totals.EstimatedCalls > 0), m.Totals.Calls)
		tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "  GRANTEE\tSTATUS\tBUDGET\tCALLS\tTOTAL\tBY PURPOSE")
		for _, g := range m.Grantees {
			status := "revoked"
			if g.GrantActive {
				status = "active"
			}
			budgetStr := "unlimited"
			if g.TokenLimit > 0 {
				budgetStr = fmt.Sprintf("%d/%d (%s)", g.PeriodUsedTokens, g.TokenLimit, g.BudgetPeriod)
			}
			pParts := make([]string, 0, len(g.ByPurpose))
			for _, p := range g.ByPurpose {
				pParts = append(pParts, fmt.Sprintf("%s=%d", p.Purpose, p.TotalTokens))
			}
			name := g.GranteeUsername
			if !g.GranteeDeleted {
				name = "@" + name
			}
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%d%s\t%s\t%s\n",
				name, status, budgetStr, g.Totals.Calls, formatCLIEstSuffix(g.Totals.EstimatedCalls),
				formatCLITokens(g.Totals.TotalTokens, g.Totals.EstimatedCalls > 0),
				strings.Join(pParts, ", "),
			)
		}
		_ = tw.Flush()
	}
	return 0
}
