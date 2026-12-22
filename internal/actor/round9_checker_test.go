package actor

import (
	"context"
	"errors"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/bashgate"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

func g8Judge(t *testing.T, cmd string, human bool, pol model.PodBashApprovalPolicy) bashgate.Decision {
	d, err := bashgate.NewRuleEngine().Evaluate(context.Background(), bashgate.EvalRequest{Command: cmd, Tool: "bash", HumanStarted: human, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// End to end through the actor: timer turn, only `echo *` allowed.
func TestG8SB_ActorCRRunsUnasked(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	ctx := context.Background()
	pod, _ := h.st.CreatePod(ctx, model.Pod{ID: "p1", OwnerUserID: "u1", Slug: "p1"})
	pod, _ = h.st.UpdatePodBashApprovalPolicy(ctx, pod.ID, &model.PodBashApprovalPolicy{Mode: "rules", Rules: []model.BashApprovalRule{{Action: "allow", Pattern: "echo *"}}})
	cmd := "echo ok \\\r\nrm -rf /workspace/data"
	for id, human := range map[string]bool{"b1": true, "b2": false} { // a bot can have one open card
		bot, _ := h.st.CreateBot(ctx, model.Bot{ID: id, PodID: pod.ID, Name: "bot-" + id, Model: "m1"})
		tc := &toolCtx{ctx: ctx, pod: pod, bot: bot, toolCallID: "c1", wakeSource: model.BashApprovalWakeSource{EventType: model.EventTimer, HumanStarted: human}}
		out, err := h.engine.toolBash(tc, map[string]any{"command": cmd})
		t.Logf("human=%v err=%v gated=%v out=%q", human, err, tc.approvalOut != nil, out)
		if tc.approvalOut == nil {
			t.Errorf("BYPASS human=%v: command reached the sandbox with no approval", human)
		}
	}
}

// Always-allow on a command with an assignment/redirect stores a broader rule.
func TestG8SB_AlwaysAllowBroaderThanApproved(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	ctx := context.Background()
	for _, c := range []struct{ approved, later string }{
		{`CI=1 make test`, `MAKEFLAGS='--eval=$(shell id)' make test`},
		{`make test > /workspace/log`, `make test > /workspace/src/main.go`},
		{`make test < a.txt`, `make test < "$SECRET"`},
		{`rmdir "a b"`, `rmdir a b`},
	} {
		pol := model.PodBashApprovalPolicy{Mode: "rules"}
		d := g8Judge(t, c.approved, false, pol)
		p := model.BashApprovalPayload{Tool: "bash", Command: c.approved, Cwd: "/workspace", SuggestedAllowPattern: d.SuggestedAllowPattern, CanAlwaysAllow: d.CanAlwaysAllow}
		next, err := h.engine.planAlwaysAllowInsertion(ctx, pol, nil, nil, p, d.SuggestedAllowPattern)
		if err != nil {
			t.Errorf("refused %q: %v", c.approved, err)
			continue
		}
		if again := g8Judge(t, c.approved, false, next); again.Action != bashgate.ActionAllow {
			t.Errorf("rule %q does not allow %q itself", d.SuggestedAllowPattern, c.approved)
		}
		if after := g8Judge(t, c.later, false, next); after.Action != bashgate.ActionAsk {
			t.Errorf("approved %q -> rule %q, which also runs %q", c.approved, d.SuggestedAllowPattern, c.later)
		}
	}
}

// Locked encrypted Pod: the store hides the policy (nil) and the gate reads
// that as "off".
func TestG8SB_LockedPodGateFailsOpen(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	ctx := context.Background()
	dek := make([]byte, 32)
	dek[0] = 1
	pod, _ := h.st.CreatePod(ctx, model.Pod{ID: "p2", OwnerUserID: "u1", Slug: "p2", Encrypted: true})
	h.kr.unlock(pod.ID, dek)
	pod, err := h.st.UpdatePodBashApprovalPolicy(ctx, pod.ID, &model.PodBashApprovalPolicy{Mode: "all"})
	if err != nil {
		t.Fatal(err)
	}
	bot, _ := h.st.CreateBot(ctx, model.Bot{ID: "b2", PodID: pod.ID, Name: "bot2", Model: "m2"})
	h.kr.lock(pod.ID)
	tc := &toolCtx{ctx: ctx, pod: pod, bot: bot, toolCallID: "c1"}
	_, gated, gerr := h.engine.checkBashApprovalGate(tc, model.BashApprovalPayload{Tool: "bash", Command: "id", Cwd: "/workspace"})
	t.Logf("mode all, Pod locked mid-turn: gated=%v err=%v", gated, gerr)
	if !gated && gerr == nil {
		t.Error("gate answers 'run' for a locked Pod")
	}
	// The other two tools that ask this question.
	if _, err := h.engine.podForGate(tc); !errors.Is(err, model.ErrPodLocked) {
		t.Errorf("podForGate = %v, want ErrPodLocked", err)
	}
	h.kr.unlock(pod.ID, dek)
	if p, err := h.engine.podForGate(tc); err != nil || p.BashApprovalPolicy == nil {
		t.Errorf("after unlocking: %+v, %v", p.BashApprovalPolicy, err)
	}
	tc.pod.ID = "gone"
	if _, _, err := h.engine.checkBashApprovalGate(tc, model.BashApprovalPayload{Tool: "bash", Command: "id", Cwd: "/workspace"}); err == nil {
		t.Error("gate answers 'run' when the Pod cannot be read")
	}
}

// 24 concurrent approvals of one pending row, plus one with another bot's ID:
// exactly one wins and the command runs once.
func TestG8SB_ConcurrentApproveRunsOnce(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	ctx := context.Background()
	pod, _ := h.st.CreatePod(ctx, model.Pod{ID: "p3", OwnerUserID: "u1", Slug: "p3"})
	pod, _ = h.st.UpdatePodBashApprovalPolicy(ctx, pod.ID, &model.PodBashApprovalPolicy{Mode: "all"})
	bot, _ := h.st.CreateBot(ctx, model.Bot{ID: "b3", PodID: pod.ID, Name: "bot3", Model: "m3"})
	other, _ := h.st.CreateBot(ctx, model.Bot{ID: "b4", PodID: pod.ID, Name: "bot4", Model: "m3"})
	h.llm.byModel["m3"] = []model.ChatResponse{{ToolCalls: []model.ToolCall{toolCallJSON("c1", "bash", map[string]any{"command": "touch once"})}}, {Content: "done"}}
	_, _ = h.engine.SendUserMessage(ctx, bot.ID, "alice", "go")
	waitFor(t, func() bool { l, _ := h.st.ListPendingBashApprovalsByBot(ctx, bot.ID); return len(l) == 1 }, "pending")
	l, _ := h.st.ListPendingBashApprovalsByBot(ctx, bot.ID)
	if _, err := h.engine.ResolveBashApproval(ctx, other.ID, l[0].ID, "alice", model.BashApprovalActionRequest{Decision: "approve"}, true); err == nil {
		t.Error("approved through another bot's ID")
	}
	if _, err := h.engine.ResolveBashApproval(ctx, bot.ID, l[0].ID, "alice", model.BashApprovalActionRequest{Decision: "approve", CommandSHA256: "00"}, true); err == nil {
		t.Error("approved with a wrong hash")
	}
	res := make(chan error, 24)
	for i := 0; i < 24; i++ {
		go func() {
			_, err := h.engine.ResolveBashApproval(ctx, bot.ID, l[0].ID, "alice", model.BashApprovalActionRequest{Decision: "approve"}, true)
			res <- err
		}()
	}
	ok := 0
	for i := 0; i < 24; i++ {
		if <-res == nil {
			ok++
		}
	}
	waitFor(t, func() bool {
		a, _ := h.st.GetBashApproval(ctx, l[0].ID)
		return a.Status == model.BashApprovalStatusExecuted
	}, "executed")
	if _, err := h.st.ClaimApprovedBashApprovalForRun(ctx, l[0].ID, bot.ID); err == nil {
		t.Error("claimed twice")
	}
	t.Logf("successful approvals: %d of 24", ok)
	if ok != 1 {
		t.Errorf("want exactly 1")
	}
}
