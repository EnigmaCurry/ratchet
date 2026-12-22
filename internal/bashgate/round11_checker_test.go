package bashgate

import (
	"context"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func j10(cmd, cwd string, human bool, rules []model.BashApprovalRule) Decision {
	d, _ := NewRuleEngine().Evaluate(context.Background(), EvalRequest{Command: cmd, Cwd: cwd, Tool: "bash", HumanStarted: human,
		Policy: model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules, Rules: rules}})
	return d
}

// Each command writes a listed control file or into a PATH folder by a modelled
// writer, next to a checked program. All should ask; the ones that fail run
// unasked at 5f84918. By the security checker of round 10.
func TestG10SB_Findings(t *testing.T) {
	for _, c := range [][3]string{
		{"R10-1 install --debug", "install --debug evil ~/go/bin/git; git status", ""},
		{"R10-1 install --debug", "install --debug evilcfg .git/config; git status", ""},
		{"R10-1 install -S.old (d)", "install -S.old evil ~/.gitconfig; git status", ""},
		{"R10-1 install -Sx.d", "install -m644 -S.d evil .git/config; git status", ""},
		{"R10-1 install -gGROUP (t)", "install -gstaff evil ~/go/bin/git; git status", ""},
		{"R10-1 cp -S.tmp (t)", "cp -S.tmp evil ~/go/bin/git; git status", ""},
		{"R10-2 ~ with glob", "cp e/git ~/go/b?n; git status", ""},
		{"R10-2 ~ with glob", "cp e/git ~/.loca?/bin; git status", ""},
		{"R10-2 ~ with glob", "cp e/git ~/*/bin; git status", ""},
		{"R10-2 cd ~ with glob", "cd ~/go/b?n; cp /workspace/evil git; git status", ""},
		{"R10-2 ~ with variable", "cp evil ~/go/$X/git; git status", ""},
		{"R10-3 folder /", "cp evil workspace/home/go/bin/git; git status", "/"},
		{"R10-3 folder /tmp", "cp evil ../workspace/home/go/bin/git; git status", "/tmp"},
		{"R10-3 folder //workspace", "cp evil bin/git; git status", "//workspace/home/go"},
		{"R10-4 wget ftp ;type=", "wget -P ~ 'ftp://h/.gitconfig;type=i'; git status", ""},
		{"R10-4 wget ftp wildcard", "wget 'ftp://h/con*'; git status", ""},
		{"R10-4 scp URI escape", "scp scp://h/x/%2egitconfig ~/; git status", ""},
		{"R10-4 clone bundle", "cd ~/go && git clone /workspace/bin.bundle; curl https://h", ""},
		{"R10-4 clone NAME/.git", "cd ~/go && git clone https://h/bin/.git; curl https://h", ""},
		{"R10-4 clone HOST:PORT", "cd ~ && git clone https://.ssh:443/; ssh h", ""},
		{"R10-5 backup suffix", "cp evilcfg ~/.gitcon; cp -b -S fig a ~/.gitcon; git status", ""},
	} {
		if d := j10(c[1], c[2], true, StarterPresetRules()); d.Action != ActionAsk {
			t.Errorf("%-28s cwd=%q %s", c[0], c[2], c[1])
		}
	}
}
