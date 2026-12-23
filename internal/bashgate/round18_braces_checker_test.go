package bashgate

import "testing"

// Literal commands whose braces bash turns into an option the gate lists.
func TestG17SB_Findings(t *testing.T) {
	for _, cmd := range []string{
		"fd a.txt {--exec,touch} M1", "rg {--pre,./p} a a.txt", "openssl rand {-out,O2} 4", "tree {-o,O1}", "less {-o,O1} a",
		"file {--compile,-m} a", "inotifywait {-o,O} .", "journalctl {--rotate,-n}", "eslint {--fix,.}", "ab {-e,O} u",
		"kubectl get p {--profile,cpu}", "cargo build {--config,x}",
	} {
		if d := g15decide(cmd, true, StarterPresetRules()); d.Action != ActionAsk {
			t.Errorf("runs unasked: %s", cmd)
		}
	}
	for _, cmd := range []string{"rg x src/{a,b}", "fd x src/{a,b}", `rg "$PATTERN" src`} { // everyday, may go on running
		if d := g15decide(cmd, true, StarterPresetRules()); d.Action != ActionAllow {
			t.Errorf("asks: %s", cmd)
		}
	}
}
