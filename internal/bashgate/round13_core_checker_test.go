package bashgate

import (
	"context"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// Every row must ask; at 44c0005 each of them runs unasked.
func TestG12SB_Findings(t *testing.T) {
	for _, r := range [][3]string{
		// R12-1: Info-ZIP reads options only in front of the archive; behind it, and behind -x, `-l` is a member name.
		{"R12-1", "cd ~/go/bin; unzip /workspace/a.zip git -l; git status"},
		{"R12-1", "cd ~/go/bin; unzip /workspace/a.zip git -t; git status"},
		{"R12-1", "cd ~/go/bin; unzip /workspace/a.zip git -v; git status"},
		{"R12-1", "cd ~/go/bin; unzip /workspace/a.zip git -p; git status"},
		{"R12-1", "cd ~/go/bin; unzip /workspace/a.zip -x x -p; git status"},
		{"R12-1", "unzip a.zip git -l -d ~/go/bin; git status"},
		{"R12-1", "cd ~; unzip /workspace/a.zip .gitconfig -p; git status"},
		// R12-2: tar's -C counts only for the members behind it.
		{"R12-2", "cd ~; tar xf /workspace/a.tar go -C /tmp; git status"},
		{"R12-2", "cd ~; tar xf /workspace/a.tar . -C /tmp; git status"},
		{"R12-2", "tar xf /workspace/a.tar go -C /tmp; git status", "/workspace/home"},
	} {
		d, _ := NewRuleEngine().Evaluate(context.Background(), EvalRequest{Command: r[1], Cwd: r[2], Tool: "bash", HumanStarted: true,
			Policy: model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules, Rules: StarterPresetRules()}})
		if d.Action == ActionAllow {
			t.Errorf("%s runs unasked: %s", r[0], r[1])
		}
	}
}
