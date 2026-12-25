package actor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/bashgate"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/podsvc"
	"github.com/google/uuid"
)

// ErrBashApprovalOwnerRequired is returned when a non-owner attempts to use
// always_allow (which mutates the Pod's bash approval policy).
var ErrBashApprovalOwnerRequired = errors.New("only the Pod owner can modify bash approval rules")

// ErrBashApprovalPolicyInvalid is returned when always_allow is requested on an
// opaque command, in mode "all", or with an invalid pattern.
var ErrBashApprovalPolicyInvalid = errors.New("cannot add always-allow rule for this approval")

// approvalExpiryInterval controls how often the background sweeper checks for
// expired pending approvals.
const approvalExpiryInterval = 15 * time.Second

func (e *Engine) now() time.Time {
	e.gateMu.RLock()
	fn := e.clock
	e.gateMu.RUnlock()
	if fn != nil {
		return fn().UTC()
	}
	return time.Now().UTC()
}

// SetClock injects a deterministic clock for tests (zero real sleeps).
func (e *Engine) SetClock(fn func() time.Time) {
	e.gateMu.Lock()
	e.clock = fn
	e.gateMu.Unlock()
}

// SetBashGate overrides the bash approval Judge (defaults to bashgate.NewRuleEngine()).
func (e *Engine) SetBashGate(j bashgate.Judge) {
	e.gateMu.Lock()
	e.gate = j
	e.gateMu.Unlock()
}

func (e *Engine) bashGate() bashgate.Judge {
	e.gateMu.RLock()
	j := e.gate
	e.gateMu.RUnlock()
	if j != nil {
		return j
	}
	return bashgate.NewRuleEngine()
}

func (e *Engine) bashApprovalStore() model.BashApprovalStore {
	if e.deps.Store == nil {
		return nil
	}
	st, _ := e.deps.Store.(model.BashApprovalStore)
	return st
}

func (e *Engine) hasPendingBashApproval(ctx context.Context, botID string) bool {
	st := e.bashApprovalStore()
	if st == nil {
		return false
	}
	has, err := st.HasPendingBashApproval(ctx, botID, e.now())
	return err == nil && has
}

// approvalActivity says in the list of bots what the bot waits for.
func (e *Engine) approvalActivity(ctx context.Context, botID string) string {
	if st := e.bashApprovalStore(); st != nil {
		if list, err := st.ListPendingBashApprovalsByBot(ctx, botID); err == nil && len(list) > 0 && model.IsFileWriteTool(list[0].Payload.Tool) {
			return "Awaiting " + list[0].Payload.Tool + " approval"
		}
	}
	return "Awaiting bash approval"
}

// updateWakeSource updates turnEventContext's wake source for both real bots
// and child tasks, reusing isHumanUserEvent as the single human-input
// classifier.
//
// Conservative sticky-false rule (ruling d):
//   - Human-started is true ONLY when direct human input (isHumanUserEvent:
//     user_message including verified linked Matrix owner messages,
//     interview_response, secret_response) entered the turn AND no non-human
//     event (timer, webhook, peer bot, process exit, monitor, task_event,
//     system_notice) has entered the same turn.
//   - If a turn mixes human and non-human events (either coalesced in
//     preDrained or injected mid-turn), untrusted non-human content is in the
//     prompt context, so humanStarted remains false (conservative ask).
//   - EventBashApprovalResponse is NEVER itself human input: it restores the
//     suspended turn's original WakeSource so approving one command in a timer
//     or bot turn does not un-gate the rest of that turn.
func (e *Engine) updateWakeSource(state *turnEventContext, pod model.Pod, ev *model.MailboxEvent) {
	if ev == nil {
		return
	}
	p := parseInboxPayload(ev.Payload)

	if ev.EventType == model.EventBashApprovalResponse || p.ApprovalWakeSource != nil {
		if p.ApprovalWakeSource != nil {
			saved := *p.ApprovalWakeSource
			if !state.wakeInitialized {
				state.wakeInitialized = true
				state.wakeSource = saved
				if saved.HumanStarted {
					state.hasHumanWake = true
				} else {
					state.nonHumanTainted = true
				}
				return
			}
			// Coalesced with an earlier event in the same turn: apply sticky-false.
			if !saved.HumanStarted {
				state.nonHumanTainted = true
				state.wakeSource.HumanStarted = false
				if state.hasHumanWake {
					state.wakeSource.Mixed = true
					state.wakeSource.Label = mixedWakeLabel(state.wakeSource.Label, saved.Label)
				}
			}
			return
		}
		// Approval response with no saved wake metadata: fail conservative (non-human).
		state.wakeInitialized = true
		state.nonHumanTainted = true
		state.wakeSource.HumanStarted = false
		return
	}

	if isHumanUserEvent(ev.EventType) {
		// Interview Skip, Secret Cancel, or a response to a prompt that began
		// in a non-human turn stays non-human-tainted (mixed is sticky-false)
		// and preserves the originating hop count.
		if p.NonHumanResponse || p.OriginNonHuman {
			label := ev.EventType
			switch {
			case p.NonHumanResponse && ev.EventType == model.EventInterviewResponse:
				label = "interview skipped"
			case p.NonHumanResponse && ev.EventType == model.EventSecretResponse:
				label = "secret declined"
			case p.OriginNonHuman:
				label = mixedWakeLabel("non-human", formatHumanWakeLabel(p.Sender, p.Origin))
			}
			nonHuman := model.BashApprovalWakeSource{
				EventType:    ev.EventType,
				Sender:       p.Sender,
				Origin:       p.Origin,
				Hop:          ev.HopCount,
				MaxHops:      e.maxHops(),
				HumanStarted: false,
				Mixed:        p.OriginNonHuman && !p.NonHumanResponse,
				Label:        label,
			}
			state.nonHumanTainted = true
			if !state.wakeInitialized {
				state.wakeInitialized = true
				state.wakeSource = nonHuman
				return
			}
			if state.hasHumanWake {
				nonHuman.Mixed = true
				nonHuman.Label = mixedWakeLabel(state.wakeSource.Label, nonHuman.Label)
			}
			state.wakeSource = nonHuman
			return
		}
		humanLabel := formatHumanWakeLabel(p.Sender, p.Origin)
		state.hasHumanWake = true
		if !state.wakeInitialized {
			state.wakeInitialized = true
			state.wakeSource = model.BashApprovalWakeSource{
				EventType:    ev.EventType,
				Sender:       p.Sender,
				Origin:       p.Origin,
				Hop:          ev.HopCount,
				MaxHops:      e.maxHops(),
				HumanStarted: true,
				Label:        humanLabel,
			}
			return
		}
		if state.nonHumanTainted {
			// Mixed turn: non-human context already present; stay conservative (ask).
			state.wakeSource.HumanStarted = false
			state.wakeSource.Mixed = true
			state.wakeSource.Label = mixedWakeLabel(state.wakeSource.Label, humanLabel)
		}
		return
	}

	// Non-human wake (timer, webhook, peer bot, process, monitor, task_event, system_notice, ...).
	nonHuman := model.BashApprovalWakeSource{
		EventType:     ev.EventType,
		Sender:        p.Sender,
		SenderPodSlug: p.SenderPodSlug,
		Origin:        p.Origin,
		Hop:           ev.HopCount,
		MaxHops:       e.maxHops(),
		HumanStarted:  false,
		Label:         e.formatNonHumanWakeLabel(pod, ev, p),
	}
	state.nonHumanTainted = true
	if !state.wakeInitialized {
		state.wakeInitialized = true
		state.wakeSource = nonHuman
		return
	}
	if state.hasHumanWake {
		nonHuman.Mixed = true
		nonHuman.Label = mixedWakeLabel(state.wakeSource.Label, nonHuman.Label)
	}
	state.wakeSource = nonHuman
}

func formatHumanWakeLabel(sender, origin string) string {
	who := strings.TrimSpace(sender)
	via := ""
	if origin == model.MessageOriginMatrix {
		via = " via Matrix"
	}
	if who != "" {
		return fmt.Sprintf("user (%s%s)", who, via)
	}
	if via != "" {
		return "user (Matrix)"
	}
	return "user"
}

func (e *Engine) formatNonHumanWakeLabel(pod model.Pod, ev *model.MailboxEvent, p inboxPayload) string {
	switch ev.EventType {
	case model.EventTimer:
		return "timer"
	case model.EventWebhook:
		if s := strings.TrimSpace(p.Sender); s != "" {
			return fmt.Sprintf("webhook (%s)", s)
		}
		return "webhook"
	case model.EventBotMessage:
		who := strings.TrimSpace(p.Sender)
		if who == "" {
			who = "peer"
		}
		if slug := strings.TrimSpace(p.SenderPodSlug); slug != "" && slug != pod.Slug {
			who = slug + "/" + who
		}
		return fmt.Sprintf("bot (%s, hop %d/%d)", who, ev.HopCount, e.maxHops())
	case model.EventProcessExit:
		return "process"
	case model.EventMonitor:
		return "monitor"
	case model.EventTaskEvent:
		if s := strings.TrimSpace(p.Sender); s != "" {
			return fmt.Sprintf("task (%s)", s)
		}
		return "task"
	case model.EventSystemNotice:
		return "system"
	default:
		if ev.EventType != "" {
			return ev.EventType
		}
		return "non-human"
	}
}

func mixedWakeLabel(a, b string) string {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" {
		return b
	}
	if b == "" || a == b {
		return a
	}
	if strings.HasPrefix(a, "mixed: ") {
		if strings.Contains(a, b) {
			return a
		}
		return a + " + " + b
	}
	return "mixed: " + a + " + " + b
}

// resolveToolCwd resolves the effective working directory for bash/monitor
// tools: explicit args.cwd -> bot.DefaultCwd -> "/workspace".
func resolveToolCwd(argCwd, botDefaultCwd string) string {
	if c := strings.TrimSpace(argCwd); c != "" {
		return c
	}
	if c := strings.TrimSpace(botDefaultCwd); c != "" {
		return c
	}
	return "/workspace"
}

// podForGate reads the Pod again, so that a changed policy applies to the next
// command. It refuses when the policy cannot be read: a Pod that was locked in
// the middle of a turn hides it, and that must not look like "off".
func (e *Engine) podForGate(tc *toolCtx) (model.Pod, error) {
	if e.deps.Store == nil {
		return tc.pod, nil
	}
	pod, err := e.deps.Store.GetPod(tc.ctx, tc.pod.ID)
	if err != nil {
		return model.Pod{}, fmt.Errorf("the Pod's approval policy could not be read, so nothing was run: %w", err)
	}
	if pod.BashApprovalPolicyUnread {
		return model.Pod{}, fmt.Errorf("the Pod's approval policy could not be read, so nothing was run: %w", model.ErrPodLocked)
	}
	return pod, nil
}

// refuseProtectedOutput is for the tools that save an image under a name the bot gives. An
// image is of no use as a control file, so where write_file would ask they refuse.
func (e *Engine) refuseProtectedOutput(tc *toolCtx, file string) error {
	pod, err := e.podForGate(tc)
	if err != nil {
		return err
	}
	if pod.BashApprovalPolicy == nil || pod.BashApprovalPolicy.EffectiveMode() == model.BashApprovalModeOff {
		return nil
	}
	policy := *pod.BashApprovalPolicy
	policy.Rules = nil // a rule for write_file is not for images
	dec, err := e.bashGate().Evaluate(tc.ctx, bashgate.EvalRequest{
		Tool: model.BashApprovalToolWriteFile, Path: file, Cwd: resolveToolCwd("", tc.bot.DefaultCwd), HumanStarted: tc.wakeSource.HumanStarted,
		Policy: policy, PodEnv: tc.pod.Env, BotEnv: tc.bot.Env,
	})
	if err != nil {
		return fmt.Errorf("approval gate evaluation failed: %w", err)
	}
	if dec.Action == bashgate.ActionAllow {
		return nil
	}
	why := dec.OpaqueReason
	if why == "" {
		why = strings.TrimSuffix(dec.Reason, ".")
	}
	return fmt.Errorf("an image is not saved there: %s. Save it under another name, or give no path", why)
}

// checkBashApprovalGate evaluates a bash or monitor command, or a file write, against the Pod's
// current approval policy. If the command must ask, it persists a durable
// bash_approvals row, sets tc.approvalOut, and returns the serialized
// BashApprovalPrompt JSON with gated=true.
func (e *Engine) checkBashApprovalGate(tc *toolCtx, payload model.BashApprovalPayload) (string, bool, error) {
	promptJSON, gated, _, err := e.checkGate(tc, payload)
	return promptJSON, gated, err
}

// checkGate also reports whether it was a rule that allowed the call.
func (e *Engine) checkGate(tc *toolCtx, payload model.BashApprovalPayload) (promptJSON string, gated, byRule bool, err error) {
	pod, err := e.podForGate(tc)
	if err != nil {
		return "", false, false, err
	}
	if pod.BashApprovalPolicy == nil || pod.BashApprovalPolicy.EffectiveMode() == model.BashApprovalModeOff {
		return "", false, false, nil
	}

	policy := *pod.BashApprovalPolicy
	dec, err := e.bashGate().Evaluate(tc.ctx, bashgate.EvalRequest{
		Command:      payload.Command,
		Path:         payload.FilePath,
		Cwd:          payload.Cwd,
		Tool:         payload.Tool,
		Background:   payload.Background,
		HumanStarted: tc.wakeSource.HumanStarted,
		Policy:       policy,
		PodEnv:       tc.pod.Env, // what RunBash and StartMonitor pass on
		BotEnv:       tc.bot.Env,
	})
	if err != nil {
		return "", false, false, fmt.Errorf("approval gate evaluation failed: %w", err)
	}
	if dec.Action == bashgate.ActionAllow {
		return "", false, dec.MatchedRulePattern != "", nil
	}

	aprStore := e.bashApprovalStore()
	if aprStore == nil {
		return "", false, false, fmt.Errorf("approval gate is enabled but store does not support bash approvals")
	}

	// Synchronously expire any overdue pending row for this bot before creating
	// a new approval so its timeline decision is recorded and it never blocks
	// CreateBashApproval with ErrBashApprovalAlreadyOpen.
	e.sweepExpiredApprovalsForBot(tc.ctx, tc.bot.ID)

	now := e.now()
	var expiresAt *time.Time
	if h := policy.EffectiveTimeoutHours(); h > 0 {
		exp := now.Add(time.Duration(h) * time.Hour)
		expiresAt = &exp
	}

	payload.Mode = dec.Mode
	payload.Reason = dec.Reason
	payload.ReasonParts = dec.ReasonParts
	payload.MatchedRuleIndex = dec.MatchedRuleIndex
	payload.MatchedRulePattern = dec.MatchedRulePattern
	payload.Opaque = dec.Opaque
	payload.OpaqueReason = dec.OpaqueReason
	payload.TriggerCommands = dec.TriggerCommands
	payload.SuggestedAllowPattern = dec.SuggestedAllowPattern
	payload.AllowPatternExactOnly = dec.AllowPatternExactOnly
	payload.CanAlwaysAllow = dec.CanAlwaysAllow
	payload.WakeSource = tc.wakeSource
	payload.ChainID = tc.chainID
	payload.HopCount = tc.hop
	if tc.requester.botID != "" {
		payload.Requester = &model.BashApprovalRequester{
			BotID:   tc.requester.botID,
			PodID:   tc.requester.podID,
			ChainID: tc.requester.chainID,
			Hop:     tc.requester.hop,
			TaskID:  tc.requester.taskID,
		}
	}

	apr, err := aprStore.CreateBashApproval(tc.ctx, model.BashApproval{
		PodID:         pod.ID,
		BotID:         tc.bot.ID,
		ToolCallID:    tc.toolCallID,
		Status:        model.BashApprovalStatusPending,
		CommandSHA256: model.ComputeBashApprovalHash(pod.ID, tc.bot.ID, payload),
		Payload:       payload,
		ExpiresAt:     expiresAt,
		CreatedAt:     now,
	})
	if err != nil {
		return "", false, false, err
	}

	e.publishPodApprovalCountUpdate(tc.ctx, pod.ID)

	prompt := apr.ToPrompt()
	tc.approvalOut = &prompt
	b, _ := json.Marshal(prompt)
	return string(b), true, false, nil
}

// ResolveBashApproval processes an operator's Approve or Deny click for a
// pending bash/monitor command approval.
func (e *Engine) ResolveBashApproval(ctx context.Context, botID, approvalID, who string, req model.BashApprovalActionRequest, isPodOwner bool) (model.BashApprovalActionResponse, error) {
	aprStore := e.bashApprovalStore()
	if aprStore == nil {
		return model.BashApprovalActionResponse{}, fmt.Errorf("bash approvals not supported by store")
	}
	bot, err := e.deps.Store.GetBot(ctx, botID)
	if err != nil {
		return model.BashApprovalActionResponse{}, err
	}
	if bot.Archived {
		return model.BashApprovalActionResponse{}, fmt.Errorf("bot is archived")
	}
	if bot.IsTask() && bot.TaskStatus == model.TaskStatusClosed {
		return model.BashApprovalActionResponse{}, fmt.Errorf("task is closed")
	}
	pod, err := e.deps.Store.GetPod(ctx, bot.PodID)
	if err != nil {
		return model.BashApprovalActionResponse{}, err
	}
	if e.isPodLocked(pod) {
		return model.BashApprovalActionResponse{}, model.ErrPodLocked
	}

	decision := strings.ToLower(strings.TrimSpace(req.Decision))
	if decision != "approve" && decision != "deny" {
		return model.BashApprovalActionResponse{}, fmt.Errorf("invalid decision %q: must be \"approve\" or \"deny\"", req.Decision)
	}

	who = strings.TrimSpace(who)
	if who == "" {
		who = "user"
	}
	now := e.now()

	if decision == "deny" {
		reason, rerr := model.SanitizeBashApprovalReason(req.Reason)
		if rerr != nil {
			return model.BashApprovalActionResponse{}, rerr
		}
		// In one with the decision: if the Pod is locked now, either the card stays open
		// or the bot is told at unlock.
		var rec model.BashApprovalRecord
		denied, derr := aprStore.DenyBashApproval(ctx, approvalID, bot.ID, who, reason, now, func(apr model.BashApproval) *model.BashApprovalRecord {
			rec.Messages = []model.Message{approvalDecisionMessage(apr, apr.Status, who, now, reason, "")}
			e.addRefusal(&rec, pod, apr, who, formatDenyNotice(apr, who, reason), now)
			return &rec
		})
		if derr != nil {
			return model.BashApprovalActionResponse{}, derr
		}
		e.publishApprovalRecord(&rec)
		e.publishPodApprovalCountUpdate(ctx, pod.ID)
		e.wake(bot.ID)
		return model.BashApprovalActionResponse{
			ApprovalID: denied.ID,
			Status:     model.BashApprovalStatusDenied,
		}, nil
	}

	// Decision == "approve".
	var alwaysPattern string
	if req.AlwaysAllow {
		if !isPodOwner {
			return model.BashApprovalActionResponse{}, ErrBashApprovalOwnerRequired
		}
		existing, gerr := aprStore.GetBashApproval(ctx, approvalID)
		if gerr != nil {
			return model.BashApprovalActionResponse{}, gerr
		}
		if existing.BotID != bot.ID {
			return model.BashApprovalActionResponse{}, model.ErrNotFound
		}
		if existing.Payload.Opaque || !existing.Payload.CanAlwaysAllow {
			return model.BashApprovalActionResponse{}, fmt.Errorf("%w: commands this mode cannot read safely cannot be auto-allowed by rule", ErrBashApprovalPolicyInvalid)
		}
		if pod.BashApprovalPolicy == nil || pod.BashApprovalPolicy.EffectiveMode() != model.BashApprovalModeRules {
			return model.BashApprovalActionResponse{}, fmt.Errorf("%w: always-allow is only available in rules mode", ErrBashApprovalPolicyInvalid)
		}
		alwaysPattern = strings.TrimSpace(req.AlwaysAllowPattern)
		if alwaysPattern == "" {
			alwaysPattern = strings.TrimSpace(existing.Payload.SuggestedAllowPattern)
		}
		if alwaysPattern == "" {
			return model.BashApprovalActionResponse{}, fmt.Errorf("%w: pattern is required", ErrBashApprovalPolicyInvalid)
		}
		if _, verr := e.planAlwaysAllowInsertion(ctx, *pod.BashApprovalPolicy, pod.Env, bot.Env, existing.Payload, alwaysPattern); verr != nil {
			return model.BashApprovalActionResponse{}, verr
		}
	}

	var rec model.BashApprovalRecord
	approved, aerr := aprStore.ApproveBashApproval(ctx, approvalID, bot.ID, who, strings.TrimSpace(req.CommandSHA256), alwaysPattern, now, func(apr model.BashApproval) *model.BashApprovalRecord {
		ev := approvalEvent(apr, who, now)
		rec.Event = &ev
		if !req.AlwaysAllow { // otherwise the policy decides what it says
			rec.Messages = []model.Message{approvalDecisionMessage(apr, apr.Status, who, now, "", "")}
		}
		return &rec
	})
	if aerr != nil {
		return model.BashApprovalActionResponse{}, aerr
	}
	e.publishApprovalRecord(&rec)

	var updatedPolicy *model.PodBashApprovalPolicy
	if req.AlwaysAllow && alwaysPattern != "" {
		// Evaluate again on the policy that is replaced, so that an edit made in
		// the meantime is neither lost nor given a rule at the wrong place.
		savedPod, uerr := aprStore.EditPodBashApprovalPolicy(ctx, pod.ID, func(current *model.PodBashApprovalPolicy) (model.PodBashApprovalPolicy, error) {
			if current == nil {
				return model.PodBashApprovalPolicy{}, ErrBashApprovalPolicyInvalid
			}
			return e.planAlwaysAllowInsertion(ctx, *current, pod.Env, bot.Env, approved.Payload, alwaysPattern)
		})
		if uerr == nil {
			updatedPolicy = savedPod.BashApprovalPolicy
			e.publish(model.SSEEvent{Type: "pod_updated", PodID: pod.ID, Payload: PodForEvent(ctx, e.deps.Store, e.deps.Sandbox, savedPod)})
		} else {
			alwaysPattern = "" // approved, but no rule was added: do not record one
		}
	}

	if req.AlwaysAllow {
		e.appendApprovalDecisionMessage(ctx, approved, approved.Status, who, now, "", alwaysPattern)
	}
	e.publishPodApprovalCountUpdate(ctx, pod.ID)
	e.wake(bot.ID)

	return model.BashApprovalActionResponse{
		ApprovalID:         approved.ID,
		Status:             model.BashApprovalStatusApproved,
		Policy:             updatedPolicy,
		AlwaysAllowPattern: alwaysPattern,
	}, nil
}

// approvalDecisionMessage is the row that shows a decision in the bot's log.
func approvalDecisionMessage(apr model.BashApproval, verdict, who string, when time.Time, reason, alwaysAllowPattern string) model.Message {
	dec := model.BashApprovalDecision{
		ApprovalID:         apr.ID,
		Tool:               apr.Payload.Tool,
		Command:            apr.Payload.Command,
		Cwd:                apr.Payload.Cwd,
		Background:         apr.Payload.Background,
		Verdict:            verdict,
		Who:                who,
		When:               when.UTC(),
		Reason:             reason,
		AlwaysAllowPattern: alwaysAllowPattern,
	}
	raw, _ := json.Marshal(dec)
	return model.Message{
		BotID:     apr.BotID,
		PodID:     apr.PodID,
		Role:      "system",
		EventType: model.EventBashApprovalDecision,
		Sender:    who,
		ChainID:   apr.Payload.ChainID,
		HopCount:  apr.Payload.HopCount,
		Content:   string(raw),
		CreatedAt: when.UTC(),
	}
}

func (e *Engine) appendApprovalDecisionMessage(ctx context.Context, apr model.BashApproval, verdict, who string, when time.Time, reason, alwaysAllowPattern string) {
	saved, err := e.deps.Store.AppendMessage(ctx, approvalDecisionMessage(apr, verdict, who, when, reason, alwaysAllowPattern))
	if err == nil {
		e.publish(model.SSEEvent{Type: "message_created", PodID: apr.PodID, BotID: apr.BotID, Payload: saved})
	}
}

// approvalEvent is the event that wakes the bot for a decided approval, of which
// decidedBy is what it is told.
func approvalEvent(apr model.BashApproval, decidedBy string, now time.Time) model.MailboxEvent {
	payload, _ := json.Marshal(inboxPayload{
		Sender:             decidedBy,
		AlreadyAppended:    true, // for an approved command runTurn appends the output
		ApprovalID:         apr.ID,
		ApprovalDecision:   apr.Status,
		ApprovalWakeSource: &apr.Payload.WakeSource,
		ApprovalRequester:  apr.Payload.Requester,
	})
	return model.MailboxEvent{
		ID:        uuid.NewString(),
		BotID:     apr.BotID,
		PodID:     apr.PodID,
		EventType: model.EventBashApprovalResponse,
		Payload:   payload,
		ChainID:   apr.Payload.ChainID,
		HopCount:  apr.Payload.HopCount,
		Status:    model.MailboxPending,
		CreatedAt: now,
	}
}

// approvalNotice is the message that tells the bot what became of an approval.
func (e *Engine) approvalNotice(pod model.Pod, apr model.BashApproval, decidedBy, body string, now time.Time) model.Message {
	return model.Message{
		BotID:     apr.BotID,
		PodID:     apr.PodID,
		Role:      "user",
		EventType: model.EventBashApprovalResponse,
		Sender:    decidedBy,
		ChainID:   apr.Payload.ChainID,
		HopCount:  apr.Payload.HopCount,
		Content:   formatEnvelope(model.EventBashApprovalResponse, pod.Slug, decidedBy, "", "", false, apr.Payload.HopCount, e.maxHops(), "", "", "", now, body),
		CreatedAt: now,
	}
}

// addRefusal adds to rec the notice that a command did not run, and the event for it.
func (e *Engine) addRefusal(rec *model.BashApprovalRecord, pod model.Pod, apr model.BashApproval, decidedBy, body string, now time.Time) {
	ev := approvalEvent(apr, decidedBy, now)
	e.addNotice(rec, ev, parseInboxPayload(ev.Payload), pod, apr, decidedBy, body, now)
}

// addNotice adds to rec a notice of what became of apr, and ev, of which p is the payload,
// as the event for it.
func (e *Engine) addNotice(rec *model.BashApprovalRecord, ev model.MailboxEvent, p inboxPayload, pod model.Pod, apr model.BashApproval, decidedBy, body string, now time.Time) {
	notice := e.approvalNotice(pod, apr, decidedBy, body, now)
	// The payload carries the text too: compaction can take the message out of the prompt.
	p.Content, p.ApprovalDecision = notice.Content, apr.Status
	ev.Payload, _ = json.Marshal(p)
	notice.OfEvent = ev.ID
	rec.Messages, rec.Event = append(rec.Messages, notice), &ev
}

func (e *Engine) publishApprovalRecord(rec *model.BashApprovalRecord) {
	for _, m := range rec.Messages {
		e.publish(model.SSEEvent{Type: "message_created", PodID: m.PodID, BotID: m.BotID, Payload: m})
	}
}

// approvalNoun is what an approval is for, in what the bot is told.
func approvalNoun(p model.BashApprovalPayload) string {
	if model.IsFileWriteTool(p.Tool) {
		return "file write"
	}
	return "command"
}

func capitalized(s string) string { return strings.ToUpper(s[:1]) + s[1:] }

func formatDenyNotice(apr model.BashApproval, who, reason string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s approval (%s, tool=%s) was refused by %s and did NOT run.", capitalized(approvalNoun(apr.Payload)), apr.ID, apr.Payload.Tool, who)
	if strings.TrimSpace(reason) != "" {
		fmt.Fprintf(&b, " Reason: %s", strings.TrimSpace(reason))
	}
	fmt.Fprintf(&b, "\nRefused %s (cwd=%s): %s", approvalNoun(apr.Payload), apr.Payload.Cwd, apr.Payload.Command)
	return b.String()
}

func formatExpiryNotice(apr model.BashApproval) string {
	noun := approvalNoun(apr.Payload)
	return fmt.Sprintf("%s approval (%s, tool=%s) timed out, not approved; the %s did NOT run.\nExpired %s (cwd=%s): %s",
		capitalized(noun), apr.ID, apr.Payload.Tool, noun, noun, apr.Payload.Cwd, apr.Payload.Command)
}

// executePendingApprovedEvents executes any approved EventBashApprovalResponse
// events in ev / preDrained under the active turn's BeginTurn/EndTurn hold and
// turnCtx before building the prompt for the next LLM step.
// Returns (proceedWithLLM=false) only if the sole event in this turn was an
// approved execution whose row was already consumed or cancelled. ranApproved
// is true when at least one approved command was claimed and executed in this
// call, so an iter==0 budget pause afterwards knows to park a continuation
// event rather than re-parking the already-executed approval event. If a command could
// not be started and the bot could not be told so either, or its output could not be
// stored, or the Pod is locked, it returns the error: the turn's events are to be queued
// again. A command that ran does not run again then.
func (e *Engine) executePendingApprovedEvents(ctx, turnCtx context.Context, pod model.Pod, bot model.Bot, ev *model.MailboxEvent, preDrained []model.MailboxEvent) (proceedWithLLM, ranApproved bool, err error) {
	aprStore := e.bashApprovalStore()
	if aprStore == nil {
		return true, false, nil
	}

	all := make([]*model.MailboxEvent, 0, 1+len(preDrained))
	all = append(all, ev)
	for i := range preDrained {
		all = append(all, &preDrained[i])
	}

	executedOrOther := false
	for _, mev := range all {
		if mev == nil {
			continue
		}
		if mev.EventType != model.EventBashApprovalResponse {
			executedOrOther = true
			continue
		}
		p := parseInboxPayload(mev.Payload)
		if p.ApprovalDecision != model.BashApprovalStatusApproved || strings.TrimSpace(p.ApprovalID) == "" {
			executedOrOther = true
			continue
		}

		freshPod, apr, cerr := e.claimApproved(ctx, aprStore, pod, bot, p.ApprovalID)
		if errors.Is(cerr, errBotStopped) {
			continue
		} else if cerr != nil {
			told, terr := e.notStarted(ctx, aprStore, pod, mev, p, cerr)
			if terr != nil {
				return false, ranApproved, terr
			}
			executedOrOther = executedOrOther || told
			continue
		}

		executedOrOther = true
		ranApproved = true
		toolLabel := apr.Payload.Tool
		if toolLabel == "" {
			toolLabel = model.BashApprovalToolBash
		}
		e.setState(ctx, pod.ID, bot.ID, model.BotStateRunningTool, toolLabel)

		var output string
		var runErr error
		switch toolLabel {
		case model.BashApprovalToolMonitor:
			output, runErr = e.executeApprovedMonitor(turnCtx, freshPod, bot, apr.Payload)
		case model.BashApprovalToolPodServices:
			svcCtx := turnCtx
			if apr.DecidedAt != nil {
				svcCtx = podsvc.WithApprovalTime(turnCtx, *apr.DecidedAt)
			}
			output, runErr = e.executeApprovedPodServices(svcCtx, freshPod, apr.Payload)
		case model.BashApprovalToolWriteFile, model.BashApprovalToolEditFile:
			output, runErr = e.runFileWrite(turnCtx, freshPod, bot, apr.Payload, true)
		default:
			output, runErr = e.executeApprovedBash(turnCtx, freshPod, bot, apr.Payload)
		}
		var body strings.Builder
		fmt.Fprintf(&body, "Approved %s (%s, tool=%s, cwd=%s) approved by %s:\n", approvalNoun(apr.Payload), apr.ID, toolLabel, apr.Payload.Cwd, apr.DecidedBy)
		if runErr != nil {
			fmt.Fprintf(&body, "error: %v", runErr)
		} else {
			body.WriteString(output)
		}

		now := e.now()
		envelope := formatEnvelope(model.EventBashApprovalResponse, pod.Slug, apr.DecidedBy, "", "", false, apr.Payload.HopCount, e.maxHops(), "", "", "", now, body.String())
		msg := model.Message{
			BotID:     bot.ID,
			PodID:     pod.ID,
			Role:      "user",
			EventType: model.EventBashApprovalResponse,
			Sender:    apr.DecidedBy,
			ChainID:   apr.Payload.ChainID,
			HopCount:  apr.Payload.HopCount,
			Content:   envelope,
			CreatedAt: now,
			OutputOf:  apr.ID,
		}
		serr := retryStore(ctx, func(ctx context.Context) error {
			saved, err := e.deps.Store.AppendMessage(ctx, msg)
			if err == nil {
				e.publish(model.SSEEvent{Type: "message_created", PodID: pod.ID, BotID: bot.ID, Payload: saved})
			} else if errors.Is(err, model.ErrBashApprovalNotApproved) {
				return nil // an earlier try was stored, and failed all the same
			}
			return err
		})
		if errors.Is(serr, model.ErrBotArchived) {
			serr = retryStore(ctx, func(ctx context.Context) error { return aprStore.MarkBashApprovalExecuted(ctx, apr.ID) })
		}
		// Only now: a recovery takes a "running" approval that is not remembered for one
		// that was cut short, and tells the bot so. That is right if the output is lost, as
		// when the Pod was locked while the command ran.
		e.setExecuting(p.ApprovalID, false)
		if serr != nil {
			return false, ranApproved, serr
		}
		if runErr != nil && model.IsFileWriteTool(apr.Payload.Tool) {
			// The card says "approved" and nothing of how it went, which for a write is
			// all there is to know: it now says that the write failed.
			e.appendApprovalDecisionMessage(ctx, apr, model.BashApprovalVerdictFailed, apr.DecidedBy, now, runErr.Error(), "")
		}
	}
	return executedOrOther, ranApproved, nil
}

var errBotStopped = errors.New("the bot is stopped")

// claimApproved claims an approved command to run it now, and remembers it as executing. It
// tries again if the store fails.
func (e *Engine) claimApproved(ctx context.Context, aprStore model.BashApprovalStore, pod model.Pod, bot model.Bot, id string) (freshPod model.Pod, apr model.BashApproval, err error) {
	// Re-check Pod unlock and bot lifecycle right before running.
	var freshBot model.Bot
	if err = retryStore(ctx, func(ctx context.Context) (err error) {
		if freshPod, err = e.deps.Store.GetPod(ctx, pod.ID); err == nil {
			freshBot, err = e.deps.Store.GetBot(ctx, bot.ID)
		}
		return err
	}); err != nil {
		return freshPod, apr, err
	}
	if e.isHeld(bot.ID) || freshBot.Archived || (freshBot.IsTask() && freshBot.TaskStatus == model.TaskStatusClosed) {
		return freshPod, apr, errBotStopped
	}
	if e.isPodLocked(freshPod) {
		return freshPod, apr, model.ErrPodLocked
	}

	// Before the claim, and until it is marked executed: an approval that is
	// "running" without this was cut by a restart (recoverRunningBashApprovals).
	added := e.setExecuting(id, true)
	var refused error
	err = retryStore(ctx, func(ctx context.Context) (err error) {
		apr, err = aprStore.ClaimApprovedBashApprovalForRun(ctx, id, bot.ID)
		if errors.Is(err, model.ErrBashApprovalNotApproved) || errors.Is(err, model.ErrBashApprovalHashMismatch) || errors.Is(err, model.ErrPodLocked) {
			refused, err = err, nil
		}
		return err
	})
	if err == nil {
		err = refused
	}
	if err != nil && added { // otherwise it ran and could not be marked executed
		e.setExecuting(id, false)
	}
	return freshPod, apr, err
}

// notStarted handles an approved command that could not be claimed because of cause. It
// reports whether the bot has something to go on with: the output of the command if it ran
// in a turn that was cut short, or the notice, stored here, that it did not run. With that
// notice the approval ends and ev becomes its event, so the bot is told once and the
// command cannot run later. It returns an error if the event must be kept.
func (e *Engine) notStarted(ctx context.Context, aprStore model.BashApprovalStore, pod model.Pod, ev *model.MailboxEvent, p inboxPayload, cause error) (told bool, err error) {
	if errors.Is(cause, model.ErrPodLocked) {
		return false, cause
	}
	why := "it could not be started (" + cause.Error() + ")"
	apr, err := aprStore.GetBashApproval(ctx, p.ApprovalID)
	switch {
	case errors.Is(err, model.ErrPodLocked):
		return false, err
	case err != nil: // told without the command
	case apr.Status == model.BashApprovalStatusExecuted, apr.Status == model.BashApprovalStatusRunning && e.isExecuting(apr.ID):
		return true, nil
	case apr.Status == model.BashApprovalStatusRunning:
		// It ran and its output is lost, or its claim was stored and failed all the same.
		// Which one is not known here, so the bot is told what holds for both.
		e.recoverRunningBashApprovals(ctx, pod.ID)
		if apr, err = aprStore.GetBashApproval(ctx, apr.ID); err != nil || apr.Status == model.BashApprovalStatusRunning {
			return false, cause
		}
		return false, nil
	case cancelledByLock(apr):
		why = "it was cancelled because the Pod was locked"
	case apr.Status != model.BashApprovalStatusApproved:
		return false, nil
	}
	var rec model.BashApprovalRecord
	now := e.now()
	if err := aprStore.CancelUnstartedBashApproval(ctx, p.ApprovalID, *ev, "system:not_started", now, func(apr model.BashApproval) *model.BashApprovalRecord {
		apr.BotID, apr.PodID, apr.Status = ev.BotID, ev.PodID, model.BashApprovalStatusCancelled
		apr.Payload.ChainID, apr.Payload.HopCount = ev.ChainID, ev.HopCount
		noun := approvalNoun(apr.Payload)
		body := fmt.Sprintf("Approved %s (%s) did NOT run: %s.", noun, apr.ID, why)
		if apr.Payload.Command != "" {
			body += fmt.Sprintf("\n%s (cwd=%s): %s", capitalized(noun), apr.Payload.Cwd, apr.Payload.Command)
		}
		e.addNotice(&rec, *ev, p, pod, apr, p.Sender, body, now)
		return &rec
	}); err != nil {
		return false, cause
	}
	ev.Payload = rec.Event.Payload
	e.publishApprovalRecord(&rec)
	return true, nil
}

// cancelledByLock reports whether an approved command was cancelled because its Pod was
// locked before it started.
func cancelledByLock(apr model.BashApproval) bool {
	return apr.Status == model.BashApprovalStatusCancelled && strings.HasPrefix(apr.DecidedBy, model.ApprovalCancelledByLockPrefix)
}

// setExecuting reports whether it changed something.
func (e *Engine) setExecuting(approvalID string, on bool) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	was := e.executing[approvalID]
	if on {
		e.executing[approvalID] = true
	} else {
		delete(e.executing, approvalID)
	}
	return was != on
}

func (e *Engine) isExecuting(approvalID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.executing[approvalID]
}

func (e *Engine) executeApprovedBash(turnCtx context.Context, pod model.Pod, bot model.Bot, p model.BashApprovalPayload) (string, error) {
	waitSecs := p.WaitSeconds
	if waitSecs <= 0 {
		waitSecs = 30
	}
	res, err := e.deps.Sandbox.RunBash(turnCtx, model.BashRequest{
		Pod:          pod,
		BotID:        bot.ID,
		BotName:      e.WorkspaceBotName(turnCtx, bot),
		BotEnv:       bot.Env,
		Command:      p.Command,
		Cwd:          p.Cwd,
		WaitSeconds:  waitSecs,
		Background:   p.Background,
		NotifyOnExit: p.NotifyOnExit,
	})
	if err != nil {
		return "", err
	}
	if res.Backgrounded {
		return fmt.Sprintf("Background process started: proc_id=%s log=%s\nDo NOT poll manage_process in a loop — end your turn now (or do independent work) and you will be woken automatically when it exits.", res.ProcID, res.LogPath), nil
	}
	e.publishWorkspaceChanged(pod, bot.ID, nil, "bash")
	inline, blobID, _ := e.spill(pod.ID, res.Output)
	var b strings.Builder
	fmt.Fprintf(&b, "exit_code: %d\n", res.ExitCode)
	b.WriteString(inline)
	if blobID != "" {
		fmt.Fprintf(&b, "\n(output spilled to blob /data/blobs/%s/%s)", pod.ID, blobID)
	}
	return b.String(), nil
}

func (e *Engine) executeApprovedMonitor(turnCtx context.Context, pod model.Pod, bot model.Bot, p model.BashApprovalPayload) (string, error) {
	ms, ok := e.deps.Sandbox.(actorMonitorSandbox)
	if !ok {
		return "", fmt.Errorf("monitor is not available in this Pod")
	}
	timeoutSecs := p.TimeoutSeconds
	if timeoutSecs <= 0 {
		timeoutSecs = 600
	}
	info, err := e.startMonitor(turnCtx, ms, model.MonitorRequest{
		Pod:            pod,
		BotID:          bot.ID,
		BotEnv:         bot.Env,
		Command:        p.Command,
		Description:    p.Description,
		Cwd:            p.Cwd,
		TimeoutSeconds: timeoutSecs,
		Persistent:     p.Persistent,
	})
	if err != nil {
		return "", err
	}
	res, _ := json.Marshal(map[string]any{
		"monitor_id":      info.MonitorID,
		"status":          "running",
		"description":     info.Description,
		"persistent":      info.Persistent,
		"timeout_seconds": info.TimeoutSeconds,
		"note":            monitorRunningNote,
	})
	return string(res), nil
}

func (e *Engine) executeApprovedPodServices(turnCtx context.Context, pod model.Pod, p model.BashApprovalPayload) (string, error) {
	verifiedMgr, ok := e.deps.Sandbox.(actorPodServicesVerified)
	if !ok {
		return "", errors.New("verified pod_services execution is not supported by this sandbox")
	}
	// Ruling 7: if /workspace/etc/services.toml was unreadable or invalid at
	// gate time, refuse execution cleanly after approval rather than running.
	if !p.ServiceConfigReadable || p.ServiceConfigTOML == "" || p.ServiceConfigSHA256 == "" {
		return "", errors.New("services.toml was unreadable or invalid at approval time; fix the file and ask again")
	}
	// Verify integrity of the stored approved TOML snapshot and confirm the
	// on-disk file has not drifted before handing the VERIFIED parsed config
	// directly to the supervisor (no second read between verification and start).
	approvedRaw := []byte(p.ServiceConfigTOML)
	verifiedCfg, perr := podsvc.ParseContext(turnCtx, approvedRaw)
	if perr != nil {
		return "", fmt.Errorf("approved services.toml could not be parsed: %w", perr)
	}
	if buildPodServicesSnapshotFromParsed(p.ServiceAction, p.ServiceName, approvedRaw, verifiedCfg).digest != p.ServiceConfigSHA256 {
		return "", errors.New("approved services snapshot hash mismatch")
	}
	curSnap := e.snapshotPodServicesForApproval(turnCtx, pod, p.ServiceAction, p.ServiceName)
	if !curSnap.readable || curSnap.digest != p.ServiceConfigSHA256 {
		return "", errors.New("services changed since approval, ask again")
	}

	var (
		st  podsvc.Status
		err error
	)
	switch p.ServiceAction {
	case "reload":
		st, err = verifiedMgr.ReloadPodServicesWithConfig(turnCtx, pod, verifiedCfg)
	case "reload_and_start":
		st, err = verifiedMgr.ReloadPodServicesWithConfig(turnCtx, pod, verifiedCfg)
		if err == nil && p.ServiceName != "" {
			svcState := ""
			for _, s := range st.Services {
				if s.Name == p.ServiceName {
					svcState = s.State
				}
			}
			if svcState != podsvc.StateRunning && svcState != podsvc.StateStarting {
				st, err = verifiedMgr.PodServiceActionWithConfig(turnCtx, pod, p.ServiceName, "start", verifiedCfg)
			}
		}
	case "start", "restart":
		st, err = verifiedMgr.PodServiceActionWithConfig(turnCtx, pod, p.ServiceName, p.ServiceAction, verifiedCfg)
	default:
		return "", fmt.Errorf("unsupported approved pod_services action %q", p.ServiceAction)
	}
	text := formatPodServices(st)
	if err != nil {
		if st.PodID == "" {
			return "", err
		}
		return "", fmt.Errorf("%v\n\n%s", err, text)
	}
	return text, nil
}

// planAlwaysAllowInsertion re-evaluates payload.Command against the live policy
// before inserting alwaysPattern, enforcing exact-match-only on destructive
// preset matches and refusing stale/ineffective insertions cleanly.
func (e *Engine) planAlwaysAllowInsertion(ctx context.Context, policy model.PodBashApprovalPolicy, podEnv, botEnv map[string]string, payload model.BashApprovalPayload, alwaysPattern string) (model.PodBashApprovalPolicy, error) {
	if policy.EffectiveMode() != model.BashApprovalModeRules {
		return model.PodBashApprovalPolicy{}, fmt.Errorf("%w: always-allow is only available in rules mode", ErrBashApprovalPolicyInvalid)
	}
	evalReq := bashgate.EvalRequest{
		Command:      payload.Command,
		Path:         payload.FilePath,
		Cwd:          payload.Cwd,
		Tool:         payload.Tool,
		Background:   payload.Background,
		HumanStarted: payload.WakeSource.HumanStarted,
		Policy:       policy,
		PodEnv:       podEnv,
		BotEnv:       botEnv,
	}
	liveDec, err := e.bashGate().Evaluate(ctx, evalReq)
	if err != nil {
		return model.PodBashApprovalPolicy{}, fmt.Errorf("%w: failed to evaluate current policy: %v", ErrBashApprovalPolicyInvalid, err)
	}
	if liveDec.Opaque {
		return model.PodBashApprovalPolicy{}, fmt.Errorf("%w: commands this mode cannot read safely cannot be auto-allowed by rule", ErrBashApprovalPolicyInvalid)
	}
	if payload.AllowPatternExactOnly || liveDec.AllowPatternExactOnly {
		exact := strings.TrimSpace(payload.SuggestedAllowPattern)
		if exact == "" {
			exact = strings.TrimSpace(liveDec.SuggestedAllowPattern)
		}
		if exact == "" || alwaysPattern != exact {
			return model.PodBashApprovalPolicy{}, fmt.Errorf("%w: this command only allows an exact-match rule (%q)", ErrBashApprovalPolicyInvalid, exact)
		}
	}
	if liveDec.Action == bashgate.ActionAllow {
		return model.PodBashApprovalPolicy{}, fmt.Errorf("%w: Pod policy changed while pending and already allows this command; approve without adding a rule", ErrBashApprovalPolicyInvalid)
	}
	nextPol, ierr := bashgate.InsertAllowRule(policy, alwaysPattern, liveDec.MatchedRuleIndex, bashgate.AlwaysAllowComment)
	if ierr != nil {
		return model.PodBashApprovalPolicy{}, fmt.Errorf("%w: %v", ErrBashApprovalPolicyInvalid, ierr)
	}
	verifyReq := evalReq
	verifyReq.Policy = nextPol
	afterDec, err := e.bashGate().Evaluate(ctx, verifyReq)
	if err != nil || afterDec.Action != bashgate.ActionAllow {
		return model.PodBashApprovalPolicy{}, fmt.Errorf("%w: pattern %q does not allow this command under the current policy", ErrBashApprovalPolicyInvalid, alwaysPattern)
	}
	return nextPol, nil
}

// approvalExpiryLoop periodically sweeps expired pending approvals.
func (e *Engine) approvalExpiryLoop(ctx context.Context) {
	defer e.wg.Done()
	ticker := time.NewTicker(approvalExpiryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.SweepExpiredApprovals(ctx)
		}
	}
}

// SweepExpiredApprovals expires any pending approvals across all unlocked Pods
// whose expires_at <= now. Locked encrypted Pods are skipped and swept on unlock.
func (e *Engine) SweepExpiredApprovals(ctx context.Context) int {
	return e.sweepExpiredApprovalsForPod(ctx, "")
}

// SweepPodExpiredApprovals expires any pending approvals in podID whose
// expires_at <= now (called from onPodUnlocked right after unlocking an
// encrypted Pod).
func (e *Engine) SweepPodExpiredApprovals(ctx context.Context, podID string) int {
	if strings.TrimSpace(podID) == "" {
		return 0
	}
	return e.sweepExpiredApprovalsForPod(ctx, podID)
}

func (e *Engine) sweepExpiredApprovalsForBot(ctx context.Context, botID string) int {
	if strings.TrimSpace(botID) == "" || e.deps.Store == nil {
		return 0
	}
	bot, err := e.deps.Store.GetBot(ctx, botID)
	if err != nil {
		return 0
	}
	return e.sweepExpiredApprovalsFiltered(ctx, bot.PodID, botID)
}

func (e *Engine) sweepExpiredApprovalsForPod(ctx context.Context, podID string) int {
	return e.sweepExpiredApprovalsFiltered(ctx, podID, "")
}

func (e *Engine) sweepExpiredApprovalsFiltered(ctx context.Context, podID, botID string) int {
	aprStore := e.bashApprovalStore()
	if aprStore == nil {
		return 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	now := e.now()
	refs, err := aprStore.ListExpiredPendingBashApprovalRefs(ctx, podID, now)
	if err != nil || len(refs) == 0 {
		return 0
	}

	expiredCount := 0
	affectedPods := map[string]bool{}
	for _, ref := range refs {
		if botID != "" && ref.BotID != botID {
			continue
		}
		pod, perr := e.deps.Store.GetPod(ctx, ref.PodID)
		if perr != nil || e.isPodLocked(pod) {
			// Locked encrypted Pod: defer decision timeline & wake until unlock.
			continue
		}
		bot, berr := e.deps.Store.GetBot(ctx, ref.BotID)
		gone := errors.Is(berr, model.ErrNotFound)
		if berr != nil && !gone {
			continue // it stays pending for the next sweep
		}
		skipWake := gone || e.shouldSkipRecoveryWake(ctx, bot)
		var rec model.BashApprovalRecord
		_, didExpire, eerr := aprStore.ExpireBashApproval(ctx, ref.ID, now, func(apr model.BashApproval) *model.BashApprovalRecord {
			if !gone {
				rec.Messages = []model.Message{approvalDecisionMessage(apr, apr.Status, apr.DecidedBy, now, "approval timed out", "")}
			}
			if !skipWake {
				e.addRefusal(&rec, pod, apr, apr.DecidedBy, formatExpiryNotice(apr), now)
			}
			return &rec
		})
		if eerr != nil || !didExpire {
			continue
		}
		expiredCount++
		affectedPods[pod.ID] = true
		e.publishApprovalRecord(&rec)
		if !skipWake {
			e.wake(bot.ID)
		} else if bot.State == model.BotStateWaitingInput {
			e.setState(ctx, pod.ID, bot.ID, model.BotStateSleeping, "")
		}
	}
	for pid := range affectedPods {
		e.publishPodApprovalCountUpdate(ctx, pid)
	}
	return expiredCount
}

// recoverRunningBashApprovals handles approvals left in status='running' after
// a daemon crash mid-execution: transitions them to 'interrupted' (never
// re-executing!) and wakes the bot with a clear recovery notice. It also runs when a Pod
// is unlocked again: commands that this process runs are left alone.
func (e *Engine) recoverRunningBashApprovals(ctx context.Context, podID string) {
	aprStore := e.bashApprovalStore()
	if aprStore == nil {
		return
	}
	refs, err := aprStore.ListRunningBashApprovalRefs(ctx, podID)
	if err != nil || len(refs) == 0 {
		return
	}
	now := e.now()
	for _, ref := range refs {
		pod, perr := e.deps.Store.GetPod(ctx, ref.PodID)
		if perr != nil || e.isPodLocked(pod) {
			continue
		}
		if e.isExecuting(ref.ID) {
			continue
		}
		// Read after that: the command may have ended since refs was read.
		apr, gerr := aprStore.GetBashApproval(ctx, ref.ID)
		if gerr != nil || apr.Status != model.BashApprovalStatusRunning {
			continue
		}
		bot, berr := e.deps.Store.GetBot(ctx, ref.BotID)
		gone := errors.Is(berr, model.ErrNotFound)
		if berr != nil && !gone {
			continue
		}
		skipWake := gone || e.shouldSkipRecoveryWake(ctx, bot)
		var rec model.BashApprovalRecord
		if err := aprStore.MarkBashApprovalInterrupted(ctx, ref.ID, func(apr model.BashApproval) *model.BashApprovalRecord {
			if !skipWake {
				noun := approvalNoun(apr.Payload)
				e.addRefusal(&rec, pod, apr, "ratchet", fmt.Sprintf("Approved %s (%s, tool=%s, cwd=%s) was interrupted by a Ratchet daemon restart, a lock of its Pod or a database error while running; do not assume it completed or re-run without checking.\nInterrupted %s: %s",
					noun, apr.ID, apr.Payload.Tool, apr.Payload.Cwd, noun, apr.Payload.Command), now)
			}
			return &rec
		}); err != nil {
			continue
		}
		e.publishApprovalRecord(&rec)
		if !skipWake {
			e.wake(bot.ID)
		}
	}
}

type podApprovalCountPayload struct {
	ID                   string `json:"id"`
	PendingApprovalCount int    `json:"pending_approval_count"`
}

// podReader is the part of the store that StoredNow needs.
type podReader interface {
	GetPod(ctx context.Context, id string) (model.Pod, error)
}

// PodForEvent returns saved, a Pod as a new bash policy left it, for the event of that: with
// its quota caps, and as it is stored once those are known.
func PodForEvent(ctx context.Context, store podReader, sandbox model.SandboxManager, saved model.Pod) model.Pod {
	setQuotaCaps(ctx, sandbox, &saved)
	return StoredNow(ctx, store, saved)
}

// StoredNow returns pod as it is stored by now, with what is known of it only while it runs.
// Someone else can have saved it since it was read, and have sent an event already: one with
// the older settings must not come after that.
func StoredNow(ctx context.Context, store podReader, pod model.Pod) model.Pod {
	now, err := store.GetPod(context.WithoutCancel(ctx), pod.ID)
	if err != nil {
		return pod
	}
	now.QuotaCPUCap, now.QuotaMemoryCapMB, now.Locked = pod.QuotaCPUCap, pod.QuotaMemoryCapMB, pod.Locked
	return now
}

// quotaCapsTimeout bounds how long setQuotaCaps waits for the sandbox.
var quotaCapsTimeout = 2 * time.Second

// setQuotaCaps puts into pod the caps that it has only because of its owner's quota. Without
// an answer of sandbox in time they are left out: the page then keeps those that it has.
func setQuotaCaps(ctx context.Context, sandbox model.SandboxManager, pod *model.Pod) {
	if sandbox == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, quotaCapsTimeout)
	defer cancel()
	of, got := *pod, make(chan model.PodVMStatus, 1)
	go func() { // can wait for the Pod's lock, whatever ctx says
		st, _ := sandbox.PodStatus(ctx, of) // no caps with an error
		got <- st
	}()
	select {
	case st := <-got:
		pod.QuotaCPUCap, pod.QuotaMemoryCapMB = st.QuotaCPUCap, st.QuotaMemoryCapMB
	case <-ctx.Done():
	}
}

// publishPodApprovalCountUpdate broadcasts an authoritative, lock-safe
// pod_updated SSE carrying only the Pod ID and current pending_approval_count
// so all open browser tabs stay in sync across cancel, archive, task close,
// lock, and expiry without leaking any Pod policy/content.
func (e *Engine) publishPodApprovalCountUpdate(ctx context.Context, podID string) {
	if e.deps.Hub == nil || strings.TrimSpace(podID) == "" {
		return
	}
	cnt := 0
	if aprStore := e.bashApprovalStore(); aprStore != nil {
		if c, cerr := aprStore.CountPendingBashApprovalsByPod(ctx, podID, e.now()); cerr == nil {
			cnt = c
		}
	}
	e.publish(model.SSEEvent{
		Type:    "pod_updated",
		PodID:   podID,
		Payload: podApprovalCountPayload{ID: podID, PendingApprovalCount: cnt},
	})
}

func (e *Engine) emitCancelledApprovalDecisions(ctx context.Context, pod model.Pod, candidates []model.BashApproval, who, reason string, now time.Time) {
	aprStore := e.bashApprovalStore()
	if aprStore == nil || len(candidates) == 0 {
		return
	}
	if strings.TrimSpace(who) == "" {
		who = "system"
	}
	for _, cand := range candidates {
		// Verify the row actually transitioned to cancelled so we never emit a
		// false cancelled decision if a concurrent approve/deny won.
		got, gerr := aprStore.GetBashApproval(ctx, cand.ID)
		if gerr != nil || got.Status != model.BashApprovalStatusCancelled {
			continue
		}
		bot, berr := e.deps.Store.GetBot(ctx, got.BotID)
		if berr != nil {
			continue
		}
		e.appendApprovalDecisionMessage(ctx, got, got.Status, who, now, reason, "")
		if bot.State == model.BotStateWaitingInput {
			e.setState(ctx, pod.ID, bot.ID, model.BotStateSleeping, "")
		}
	}
}

// CancelBotBashApprovals cancels any pending or approved-not-yet-run approvals
// for botID and its child tasks (called when archiving/deleting a bot), records
// durable cancelled decision rows in each bot's timeline, publishes SSE, and
// syncs the Pod's pending approval badge.
func (e *Engine) CancelBotBashApprovals(ctx context.Context, botID, cancelledBy string) int {
	aprStore := e.bashApprovalStore()
	if aprStore == nil {
		return 0
	}
	now := e.now()
	bot, berr := e.deps.Store.GetBot(ctx, botID)
	var pod model.Pod
	var podOK bool
	var candidates []model.BashApproval
	if berr == nil {
		if p, perr := e.deps.Store.GetPod(ctx, bot.PodID); perr == nil {
			pod = p
			podOK = true
			if !e.isPodLocked(pod) {
				targetIDs := []string{botID}
				if tasks, terr := e.deps.Store.ListTasksByParent(ctx, botID); terr == nil {
					for _, tk := range tasks {
						targetIDs = append(targetIDs, tk.ID)
					}
				}
				for _, tid := range targetIDs {
					if list, lerr := aprStore.ListPendingBashApprovalsByBot(ctx, tid); lerr == nil {
						candidates = append(candidates, list...)
					}
				}
				if appList, aerr := aprStore.ListApprovedBashApprovalsByPod(ctx, pod.ID); aerr == nil {
					idSet := map[string]bool{}
					for _, tid := range targetIDs {
						idSet[tid] = true
					}
					for _, a := range appList {
						if idSet[a.BotID] {
							candidates = append(candidates, a)
						}
					}
				}
			}
		}
	}

	n, err := aprStore.CancelPendingBashApprovalsByBot(ctx, botID, cancelledBy, now)
	if err != nil {
		return 0
	}
	if n > 0 {
		if podOK && !e.isPodLocked(pod) {
			e.emitCancelledApprovalDecisions(ctx, pod, candidates, cancelledBy, "bot archived", now)
		}
		if berr == nil && bot.State == model.BotStateWaitingInput {
			e.setState(ctx, bot.PodID, bot.ID, model.BotStateSleeping, "")
		}
		if podOK {
			e.publishPodApprovalCountUpdate(ctx, pod.ID)
		}
	}
	return n
}

// CancelTaskBashApprovals cancels any pending or approved-not-yet-run approvals
// for a single task (called when closing a task), records durable cancelled
// decision rows in the task's timeline, publishes SSE, and syncs the Pod badge.
func (e *Engine) CancelTaskBashApprovals(ctx context.Context, taskID, cancelledBy string) int {
	aprStore := e.bashApprovalStore()
	if aprStore == nil {
		return 0
	}
	now := e.now()
	task, terr := e.deps.Store.GetBot(ctx, taskID)
	var pod model.Pod
	var podOK bool
	var candidates []model.BashApproval
	if terr == nil {
		if p, perr := e.deps.Store.GetPod(ctx, task.PodID); perr == nil {
			pod = p
			podOK = true
			if !e.isPodLocked(pod) {
				if list, lerr := aprStore.ListPendingBashApprovalsByBot(ctx, taskID); lerr == nil {
					candidates = append(candidates, list...)
				}
				if appList, aerr := aprStore.ListApprovedBashApprovalsByPod(ctx, pod.ID); aerr == nil {
					for _, a := range appList {
						if a.BotID == taskID {
							candidates = append(candidates, a)
						}
					}
				}
			}
		}
	}

	n, err := aprStore.CancelPendingBashApprovalsForExactBot(ctx, taskID, cancelledBy, now)
	if err != nil {
		return 0
	}
	if n > 0 {
		if podOK && !e.isPodLocked(pod) {
			e.emitCancelledApprovalDecisions(ctx, pod, candidates, cancelledBy, "task closed", now)
		}
		if terr == nil && task.State == model.BotStateWaitingInput {
			e.setState(ctx, task.PodID, task.ID, model.BotStateSleeping, "")
		}
		if podOK {
			e.publishPodApprovalCountUpdate(ctx, pod.ID)
		}
	}
	return n
}

// CancelApprovedBashApprovalsForPod cancels approvals in status='approved'
// (approved-not-yet-run) for podID when an encrypted Pod is locked or
// auto-locked so stale approvals are never executed on a future unlock.
// When the Pod is still unlocked (e.g. manual lock before DEK eviction), it
// also appends durable cancelled decision rows and publishes SSE.
// Pending approvals stay pending (sealed).
func (e *Engine) CancelApprovedBashApprovalsForPod(ctx context.Context, podID, cancelledBy string) int {
	aprStore := e.bashApprovalStore()
	if aprStore == nil || strings.TrimSpace(podID) == "" {
		return 0
	}
	now := e.now()
	pod, perr := e.deps.Store.GetPod(ctx, podID)
	var candidates []model.BashApproval
	if perr == nil && !e.isPodLocked(pod) {
		if list, lerr := aprStore.ListApprovedBashApprovalsByPod(ctx, podID); lerr == nil {
			candidates = list
		}
	}
	n, err := aprStore.CancelApprovedBashApprovalsByPod(ctx, podID, cancelledBy, now)
	if err != nil {
		return 0
	}
	if n > 0 {
		if perr == nil && !e.isPodLocked(pod) {
			e.emitCancelledApprovalDecisions(ctx, pod, candidates, cancelledBy, "pod locked", now)
		}
		e.publishPodApprovalCountUpdate(ctx, podID)
	}
	return n
}
