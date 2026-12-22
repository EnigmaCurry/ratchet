package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

func runLLMUsage(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("llm usage", flag.ContinueOnError)
	userFlag := fs.String("user", "", "User ID or username (default: first active admin or dev user)")
	rangeFlag := fs.String("range", "30d", "Date range: today, 7d, 30d, month, all")
	fromFlag := fs.String("from", "", "Inclusive UTC start date (YYYY-MM-DD)")
	toFlag := fs.String("to", "", "Inclusive UTC end date (YYYY-MM-DD)")
	modelFlag := fs.String("model", "", "Optional model row ID, model_id, or display name filter")
	asJSON := fs.Bool("json", false, "Emit JSON output")
	fs.SetOutput(errOut)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(errOut, "ratchet llm usage: unexpected argument(s): %s\n", strings.Join(fs.Args(), " "))
		return 2
	}

	normRange, fromDay, toDay, valid := model.ResolveUsageDateRange(*rangeFlag, *fromFlag, *toFlag, time.Now().UTC())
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
		fmt.Fprintln(tw, "  MODEL\tCALLS\tPROMPT\tCOMPLETION\tCACHED\tTOTAL\tDURATION")
		for _, m := range resp.ByModel {
			lbl := m.ModelLabel
			if m.Shared && m.SharedBy != "" {
				lbl += " (" + m.SharedBy + ")"
			}
			fmt.Fprintf(tw, "  %s\t%d%s\t%d\t%d\t%s\t%s\t%s\n",
				lbl, m.Calls, formatCLIEstSuffix(m.EstimatedCalls),
				m.PromptTokens, m.CompletionTokens,
				formatCLICached(m.CachedPromptTokens),
				formatCLITokens(m.TotalTokens, m.EstimatedCalls > 0),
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
