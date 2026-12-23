package actor

import (
	"context"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// The gate judges with the folder, PATH and HOME that the command gets.
func TestGateUsesTheEnvAndFolderOfTheCall(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	ctx := context.Background()
	for _, c := range []struct {
		id, defaultCwd  string
		podEnv, botEnv  map[string]string
		command, argCwd string
		gated           bool
	}{
		{"e1", "", map[string]string{"PATH": "/workspace/bin"}, nil, "echo x > /workspace/bin/git && git status", "", true},
		{"e2", "", nil, map[string]string{"PATH": "/workspace/bin"}, "echo x > /workspace/bin/git && git status", "", true},
		{"e3", "", nil, nil, "echo x > /workspace/bin/git && git status", "", false},
		{"e4", "", map[string]string{"HOME": "/workspace/me"}, nil, "echo x > /workspace/me/.config/mise/config.toml", "", true},
		{"e7", "", nil, nil, "echo x > /workspace/me/.config/mise/config.toml", "", false},
		{"e5", "", nil, nil, "echo x > workspace/home/go/bin/git", "/", true},
		{"e6", "/workspace/home/go", nil, nil, "echo x > bin/git", "", true},
	} {
		pod, err := h.st.CreatePod(ctx, model.Pod{ID: "p" + c.id, OwnerUserID: "u1", Slug: "p" + c.id, Env: c.podEnv})
		if err != nil {
			t.Fatal(err)
		}
		if pod, err = h.st.UpdatePodBashApprovalPolicy(ctx, pod.ID, &model.PodBashApprovalPolicy{Mode: "rules"}); err != nil {
			t.Fatal(err)
		}
		bot, err := h.st.CreateBot(ctx, model.Bot{ID: "b" + c.id, PodID: pod.ID, Name: "bot-" + c.id, Model: "m1", Env: c.botEnv, DefaultCwd: c.defaultCwd})
		if err != nil {
			t.Fatal(err)
		}
		tc := &toolCtx{ctx: ctx, pod: pod, bot: bot, toolCallID: "c1", wakeSource: model.BashApprovalWakeSource{HumanStarted: true}}
		_, gated, err := h.engine.checkBashApprovalGate(tc, model.BashApprovalPayload{Tool: "bash", Command: c.command, Cwd: resolveToolCwd(c.argCwd, bot.DefaultCwd)})
		if err != nil || gated != c.gated {
			t.Errorf("%s %q: gated=%v err=%v, want %v", c.id, c.command, gated, err, c.gated)
		}
	}
}
