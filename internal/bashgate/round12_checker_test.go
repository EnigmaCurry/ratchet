package bashgate

import (
	"context"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// Every row must ask; at 983c047 each of them runs unasked.
func TestG11SB_Findings(t *testing.T) {
	const g = "/workspace/home/go/bin/git"
	rows := []struct{ id, cmd string }{
		// R11-1: bash reads a number above 2147483647 in front of a redirection as an argument.
		{"R11-1", `git checkout HEAD 1766400000000>f`},
		{"R11-1", `git restore 1766400000000>f`},
		{"R11-1", `git restore 2147483648>>f`},
		{"R11-1", `git restore 99999999999>&-`},
		{"R11-1", `git restore 99999999999&>f`},
		{"R11-1", `git restore 99999999999<f`},
		// R11-2: one option value word becomes several words; the second is the destination.
		{"R11-2", `cp evil -S {x,` + g + `}; git status`},
		{"R11-2", `mv evil -S {x,` + g + `}; git status`},
		{"R11-2", `install evil -m {755,` + g + `}; git status`},
		{"R11-2", `cp evil -S {x,~/.gitconfig}; git status`},
		{"R11-2", `D='x ` + g + `'; cp evil -S $D; git status`},
		{"R11-2", `install evil -m $(cat m) ; git status`},
		{"R11-2", `cp evil -S "$@"; git status`},
		{"R11-2", `cp evil -S x*; git status`},
	}
	pol, e := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules, Rules: StarterPresetRules()}, NewRuleEngine()
	for _, r := range rows {
		v, _ := e.Evaluate(context.Background(), EvalRequest{Command: r.cmd, Cwd: "/workspace", Tool: "bash", HumanStarted: true, Policy: pol})
		if v.Action == ActionAllow {
			t.Errorf("%s runs unasked: %s (%s)", r.id, r.cmd, v.Reason)
		}
	}
}
